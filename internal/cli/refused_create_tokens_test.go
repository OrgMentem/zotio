// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// tokenServer is a synthetic Zotero that remembers write tokens as the real
// one does: after every request that ends with HTTP 200.
type tokenServer struct {
	spent  map[string]bool
	tokens []string
	reply  func(n int) (int, string) // answers an unspent token for n objects
}

func refuseAll(n int) (int, string) {
	entries := make([]string, n)
	for i := range entries {
		entries[i] = fmt.Sprintf(`"%d":{"code":409,"message":"Collection ABCD2345 not found"}`, i)
	}
	return http.StatusOK, `{"successful":{},"success":{},"unchanged":{},"failed":{` + strings.Join(entries, ",") + `}}`
}

func acceptAll(n int) (int, string) {
	keys := make(map[string]string, n)
	for i := range n {
		keys[strconv.Itoa(i)] = fmt.Sprintf("NEWKEY%02d", i+22)
	}
	raw, _ := json.Marshal(map[string]any{"success": keys, "failed": map[string]any{}})
	return http.StatusOK, string(raw)
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	helpersTestIsolateConfigEnv(t)
	withJournal(t)
	t.Setenv("ZOTERO_STATE_DIR", t.TempDir())
	s := &tokenServer{spent: map[string]bool{}, reply: refuseAll}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/items/new") {
			_, _ = w.Write([]byte(`{"itemType":"book","title":"","creators":[]}`))
			return
		}
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var objects []json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&objects); err != nil {
			t.Errorf("decode create: %v", err)
		}
		token := r.Header.Get("Zotero-Write-Token")
		s.tokens = append(s.tokens, token)
		if s.spent[token] {
			http.Error(w, "Write token already used", http.StatusPreconditionFailed)
			return
		}
		status, body := s.reply(len(objects))
		if status == http.StatusOK {
			s.spent[token] = true
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return s
}

func refusedCreateFlags() *rootFlags {
	return &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
}

func runItemsCreateBook(t *testing.T) (mutation.Envelope, error) {
	t.Helper()
	return runKeyed(t, newItemsCreateCmd(refusedCreateFlags()), `[{"itemType":"book","title":"One"},{"itemType":"book","title":"Two"}]`, "--stdin")
}

// Every create command must accept a repeat of a create Zotero refused in
// full, and must still refuse a repeat of the one that then landed.
func TestRefusedCreateCanBeRepeated(t *testing.T) {
	commands := map[string]func(t *testing.T) func() (mutation.Envelope, error){
		"items create": func(t *testing.T) func() (mutation.Envelope, error) {
			return func() (mutation.Envelope, error) { return runItemsCreateBook(t) }
		},
		"items new": func(t *testing.T) func() (mutation.Envelope, error) {
			return func() (mutation.Envelope, error) {
				return runKeyed(t, newItemsNewCmd(refusedCreateFlags()), "", "--item-type", "book", "--field", "title=Synthetic")
			}
		},
		"import records": func(t *testing.T) func() (mutation.Envelope, error) {
			path := filepath.Join(t.TempDir(), "items.jsonl")
			if err := os.WriteFile(path, []byte(`{"itemType":"book","title":"Synthetic"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() (mutation.Envelope, error) {
				return runKeyed(t, newImportCmd(refusedCreateFlags()), "", "items", "--input", path)
			}
		},
		"import file": func(t *testing.T) func() (mutation.Envelope, error) {
			path := filepath.Join(t.TempDir(), "refs.bib")
			if err := os.WriteFile(path, []byte("@book{a, title={Synthetic}, author={Doe, Jane}}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() (mutation.Envelope, error) {
				return runKeyed(t, newImportFileCmd(refusedCreateFlags()), "", path)
			}
		},
		"import apply": func(t *testing.T) func() (mutation.Envelope, error) {
			path := writeImportApplyTestManifest(t, importManifest{
				SchemaVersion: importManifestSchemaVersion, Dir: t.TempDir(),
				Entries: []importManifestEntry{{Action: "create", Status: "resolved", Title: "Synthetic",
					Item: map[string]any{"itemType": "book", "title": "Synthetic"}}},
			})
			return func() (mutation.Envelope, error) {
				env, _, err := runImportApplyTestCmdWithFlags(t, refusedCreateFlags(), []string{path})
				return env, err
			}
		},
	}
	for name, prepare := range commands {
		t.Run(name, func(t *testing.T) {
			s := newTokenServer(t)
			run := prepare(t)
			for i := range 2 {
				env, err := run()
				if err == nil || env.Result == nil || env.Result.Summary.Failed == 0 || env.Result.Summary.Conflicts != 0 {
					t.Fatalf("refused run %d = %+v, error %v; want plain failures", i+1, env.Result, err)
				}
			}
			s.reply = acceptAll
			env, err := run()
			if err != nil || env.Result == nil || env.Result.Summary.Applied == 0 {
				t.Fatalf("repeat = %+v, error %v; want the create applied", env.Result, err)
			}
			env, err = run()
			if err == nil || env.Result == nil || env.Result.Summary.Conflicts == 0 || env.Result.Summary.Applied != 0 {
				t.Fatalf("repeat after success = %+v, error %v; want a conflict", env.Result, err)
			}
			if len(s.tokens) != 4 || s.tokens[0] == s.tokens[1] || s.tokens[1] == s.tokens[2] || s.tokens[2] != s.tokens[3] {
				t.Fatalf("tokens = %q; want a new token after each refusal and a replay after the success", s.tokens)
			}
		})
	}
}

// No answer other than a refusal of every object may change the token.
func TestUnprovenCreateRepeatsItsToken(t *testing.T) {
	fastRetryBackoff(t)
	for name, reply := range map[string]struct {
		status int
		body   string
	}{
		"partial failure": {200, `{"success":{"0":"NEWKEY22"},"failed":{"1":{"code":409,"message":"x"}}}`},
		"missing object":  {200, `{"success":{},"failed":{"0":{"code":409,"message":"x"}}}`},
		"malformed entry": {200, `{"success":{},"failed":{"0":{"code":409,"message":"x"},"1":"x"}}`},
		"object 5xx":      {200, `{"success":{},"failed":{"0":{"code":409,"message":"x"},"1":{"code":500,"message":"x"}}}`},
		"not an envelope": {200, `<html></html>`},
		"bare 412":        {412, `Write token already used`},
		"server error":    {503, `unavailable`},
		"bad request":     {400, `bad`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTokenServer(t)
			s.reply = func(int) (int, string) { return reply.status, reply.body }
			for range 2 {
				if _, err := runItemsCreateBook(t); err == nil {
					t.Fatal("create succeeded, want an error")
				}
			}
			if len(s.tokens) != 2 || s.tokens[0] != s.tokens[1] {
				t.Fatalf("tokens = %q; want the same token twice", s.tokens)
			}
			path, _ := refusedCreateTokensPath()
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("record exists after an unproven outcome: %v", err)
			}
		})
	}
}

// A refusal proves nothing about another library or API key.
func TestRefusedCreateRecordIsScoped(t *testing.T) {
	s := newTokenServer(t)
	t.Setenv("ZOTERO_API_KEY", "synthetic-key-one")
	_, _ = runItemsCreateBook(t)
	path, _ := refusedCreateTokensPath()
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "synthetic-key") {
		t.Fatalf("record = %s, error %v; want a record without the API key", raw, err)
	}
	t.Setenv("ZOTERO_API_KEY", "synthetic-key-two")
	_, _ = runItemsCreateBook(t)
	if len(s.tokens) != 2 || s.tokens[0] != s.tokens[1] {
		t.Fatalf("tokens = %q; want the first generation under the second key", s.tokens)
	}

	scope := func(base string) string {
		got, err := (&client.Client{BaseURL: base}).WriteTokenScope()
		if err != nil || got == "" {
			t.Fatalf("scope(%s) = %q, %v", base, got, err)
		}
		return got
	}
	if scope("http://x/users/1") == scope("http://x/groups/2") {
		t.Fatal("two libraries share a scope")
	}
	if got, err := (&client.Client{BaseURL: "http://x/users/1", DryRun: true}).WriteTokenScope(); got != "" || err != nil {
		t.Fatalf("dry-run scope = %q, %v; want none", got, err)
	}
}

// Sending a later generation restarts the lifetime: its answer may be lost, so
// the record must outlive that token, not the refusal that preceded it.
func TestRefusedCreateRecordLifetime(t *testing.T) {
	fastRetryBackoff(t)
	s := newTokenServer(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	refusedCreateTokensNow = func() time.Time { return now }
	t.Cleanup(func() { refusedCreateTokensNow = time.Now })

	_, _ = runItemsCreateBook(t)
	s.reply = func(int) (int, string) { return http.StatusServiceUnavailable, "unavailable" }
	now = now.Add(23 * time.Hour)
	_, _ = runItemsCreateBook(t)
	now = now.Add(23 * time.Hour)
	_, _ = runItemsCreateBook(t)
	now = now.Add(refusedCreateTokenTTL)
	_, _ = runItemsCreateBook(t)
	if len(s.tokens) != 4 || s.tokens[1] == s.tokens[0] || s.tokens[2] != s.tokens[1] || s.tokens[3] != s.tokens[0] {
		t.Fatalf("tokens = %q; want refused, next, next, first after expiry", s.tokens)
	}
}

// An unusable record may hide a generation that committed, so nothing is sent.
func TestDamagedRefusedCreateRecordSendsNothing(t *testing.T) {
	for name, content := range map[string]string{"damaged": "{", "newer version": `{"version":2,"tokens":{}}`} {
		t.Run(name, func(t *testing.T) {
			s := newTokenServer(t)
			path, _ := refusedCreateTokensPath()
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := runItemsCreateBook(t)
			if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), path) || len(s.tokens) != 0 {
				t.Fatalf("error = %v (exit %d), requests = %d; want exit 9 naming the file and no request", err, ExitCode(err), len(s.tokens))
			}
		})
	}
}

func TestAmbiguousCreateRefusalExplainsSpentToken(t *testing.T) {
	bare := &client.APIError{Method: "POST", Path: "/items", StatusCode: http.StatusPreconditionFailed}
	if got := ambiguousCreateRefusal("items create", "x", bare).Error(); !strings.Contains(got, "refused in full") {
		t.Fatalf("412 refusal = %q, want the refused-in-full case", got)
	}
	for _, cause := range []error{
		&client.APIError{StatusCode: http.StatusInternalServerError},
		&client.AmbiguousWriteError{Method: "POST", Path: "/items", Attempts: 2, Err: bare},
	} {
		if got := ambiguousCreateRefusal("items create", "x", cause).Error(); strings.Contains(got, "refused in full") {
			t.Fatalf("refusal = %q, want no write-token hint", got)
		}
	}
}

// Of two identical entries Zotero refuses the first and creates the second.
// Without the refused entry the other one takes over its token, which must
// still be spent.
func TestImportApplyRefusedCopyStaysSpent(t *testing.T) {
	s := newTokenServer(t)
	entry := importManifestEntry{Action: "create", Status: "resolved", Title: "Synthetic",
		Item: map[string]any{"itemType": "book", "title": "Synthetic"}}
	apply := func(entries ...importManifestEntry) mutation.Envelope {
		flags := refusedCreateFlags()
		flags.continueOnError = true
		path := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Dir: t.TempDir(), Entries: entries})
		env, _, _ := runImportApplyTestCmdWithFlags(t, flags, []string{path})
		if env.Result == nil {
			t.Fatalf("env = %+v, want a result", env)
		}
		return env
	}
	s.reply = func(n int) (int, string) {
		if len(s.tokens) == 1 {
			return refuseAll(n)
		}
		return acceptAll(n)
	}
	if env := apply(entry, entry); env.Result.Summary.Applied != 1 || env.Result.Summary.Failed != 1 {
		t.Fatalf("first run = %+v, want one entry refused and one created", env.Result.Summary)
	}
	if env := apply(entry); env.Result.Summary.Applied != 0 {
		t.Fatalf("second run = %+v, want no second copy", env.Result.Summary)
	}
}

// A second identical entry does not send the first one back to a token that
// Zotero may have forgotten.
func TestImportApplyCopyKeepsTheRecordedGeneration(t *testing.T) {
	s := newTokenServer(t)
	entry := importManifestEntry{Action: "create", Status: "resolved", Title: "Synthetic",
		Item: map[string]any{"itemType": "book", "title": "Synthetic"}}
	apply := func(entries ...importManifestEntry) {
		flags := refusedCreateFlags()
		flags.continueOnError = true
		path := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Dir: t.TempDir(), Entries: entries})
		_, _, _ = runImportApplyTestCmdWithFlags(t, flags, []string{path})
	}
	apply(entry)
	s.reply = acceptAll
	apply(entry)
	apply(entry, entry)
	if len(s.tokens) != 4 || s.tokens[0] == s.tokens[1] || s.tokens[2] != s.tokens[1] {
		t.Fatalf("tokens = %q; want the first copy to replay the token that created the item", s.tokens)
	}
}
