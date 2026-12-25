// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/connector"
	"zotio/internal/store"
)

func TestReadImportManifest_WithinLimitSucceeds(t *testing.T) {
	payload := `{"schema_version":2,"entries":[]}`
	m, err := readImportManifest("-", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("readImportManifest within limit: %v", err)
	}
	if m.SchemaVersion != 2 || len(m.Entries) != 0 {
		t.Fatalf("manifest = %+v, want schema_version 2 empty entries", m)
	}
}

func TestReadImportManifest_WithinLimitSucceeds_File(t *testing.T) {
	payload := `{"schema_version":2,"entries":[{"path":"/a","status":"resolved","classification":"new","action":"create"}]}`
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	m, err := readImportManifest(path, nil)
	if err != nil {
		t.Fatalf("readImportManifest file within limit: %v", err)
	}
	if len(m.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(m.Entries))
	}
}

func TestReadImportManifest_ExceedsLimitErrors_Stdin(t *testing.T) {
	over := bytes.Repeat([]byte("a"), 64<<20+1)
	_, err := readImportManifest("-", bytes.NewReader(over))
	if err == nil {
		t.Fatalf("readImportManifest over limit succeeded, want exceeded error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exceeded") {
		t.Fatalf("error = %q, want it to contain 'exceeded'", msg)
	}
	if !strings.Contains(msg, "67108864") {
		t.Fatalf("error = %q, want it to mention limit 67108864", msg)
	}
}

func TestReadImportManifest_ExceedsLimitErrors_File(t *testing.T) {
	over := bytes.Repeat([]byte("a"), 64<<20+1)
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, over, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	_, err := readImportManifest(path, nil)
	if err == nil {
		t.Fatalf("readImportManifest file over limit succeeded, want exceeded error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exceeded") {
		t.Fatalf("error = %q, want 'exceeded'", msg)
	}
	if !strings.Contains(msg, "67108864") {
		t.Fatalf("error = %q, want limit 67108864", msg)
	}
}

func TestReadImportManifest_ExactlyAtLimitSucceeds(t *testing.T) {
	base := `{"schema_version":2,"entries":[]}`
	payload := []byte(base)
	payload = append(payload[:len(payload)-1], bytes.Repeat([]byte(" "), 64<<20-len(payload))...)
	payload = append(payload, '}')
	if len(payload) != 64<<20 {
		t.Fatalf("payload len = %d, want %d", len(payload), 64<<20)
	}
	m, err := readImportManifest("-", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("readImportManifest at limit: %v", err)
	}
	if m.SchemaVersion != 2 {
		t.Fatalf("schema_version = %d, want 2", m.SchemaVersion)
	}
}

// boundImportManifest is resolved against users/111: its attach entry names
// an item of that library and its duplicate decision was made there.
func boundImportManifest() importManifest {
	m := importApplyTestManifest()
	m.Library = "users/111"
	return m
}

// isolateImportWriteEnv is isolateLibraryIdentityEnv with an API key, so the
// Web write target can be resolved.
func isolateImportWriteEnv(t *testing.T, baseURL, userID string) {
	t.Helper()
	isolateLibraryIdentityEnv(t, baseURL, userID)
	t.Setenv("ZOTERO_API_KEY", "import-identity-key")
}

func TestImportApplyRefusesManifestOfAnotherLibrary(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "111")
	path := writeImportApplyTestManifest(t, boundImportManifest())
	for name, flags := range map[string]*rootFlags{
		// An explicit --group is known before anything is written.
		"group preview": {asJSON: true, maxChanges: -1, group: "123"},
		// The desktop base writes to the key's owner, which the write client
		// resolves; the apply compares that client's library.
		"personal account apply": {asJSON: true, maxChanges: -1, yes: true},
	} {
		t.Run(name, func(t *testing.T) {
			want, args := "groups/123", []string{path}
			if flags.group == "" {
				t.Setenv("ZOTERO_USER_ID", "222")
				// A linked file makes the attach entry a write, so the library
				// is checked before any request.
				want, args = "users/222", []string{"--attach-mode", "linked-file", path}
			}
			// Nothing here may reach the real Web API.
			old := zoteroWebAPIBase
			zoteroWebAPIBase = "http://127.0.0.1:1"
			t.Cleanup(func() { zoteroWebAPIBase = old })
			env, _, err := runImportApplyTestCmdWithFlags(t, flags, args)
			if code := ExitCode(err); code != 2 {
				t.Fatalf("exit = %d (%v), want usage exit 2", code, err)
			}
			if !strings.Contains(err.Error(), "users/111") || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "import resolve") {
				t.Fatalf("error = %v, want both libraries and the import resolve remedy", err)
			}
			if env.Plan.Summary.Planned != 0 || len(env.Plan.Operations) != 0 {
				t.Fatalf("env = %+v, want no plan from a refused manifest", env)
			}
		})
	}
}

// The same library proceeds. A bound manifest whose library cannot be
// identified also proceeds, with a warning in the envelope and on stderr:
// ZOTERO_USER_ID names the Web write account, not the library desktop serves,
// and the desktop preview has not resolved the key's owner.
func TestImportApplyAcceptsManifestOfTheSameLibrary(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "111")
	path := writeImportApplyTestManifest(t, boundImportManifest())
	env, stderr, err := runImportApplyTestCmd(t, []string{"--attach-mode", "linked-file", path})
	unidentified := func(w string) bool { return strings.Contains(w, "cannot identify the library") }
	if err != nil || env.Plan.Summary.Planned != 2 || len(env.Warnings) != 2 || !unidentified(env.Warnings[0]) || !unidentified(env.Warnings[1]) || !strings.Contains(stderr, "cannot identify the library") {
		t.Fatalf("unidentified preview = %+v (warnings %q), %v; stderr=%s; want the preview with both warnings", env.Plan.Summary, env.Warnings, err, stderr)
	}
	// The mirror names the library the duplicate decisions were made in, and
	// a Web base names the write target: nothing is left to warn about.
	seedResolveMirror(t, 111)
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/111")
	if env, stderr, err = runImportApplyTestCmd(t, []string{"--attach-mode", "linked-file", path}); err != nil || env.Plan.Summary.Planned != 2 || len(env.Warnings) != 0 {
		t.Fatalf("same-library preview = %+v (warnings %q), %v; stderr=%s", env.Plan.Summary, env.Warnings, err, stderr)
	}
}

type keyOwnerFake struct {
	lookups, writes atomic.Int64
}

// keyOwnerServer answers keys/current in turn with answers (a user ID, or ""
// for a refused key, the last answer repeating), counts every other request
// as a write, and points the write route resolution at it.
func keyOwnerServer(t *testing.T, answers ...string) *keyOwnerFake {
	t.Helper()
	fake := &keyOwnerFake{}
	allowed := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(allowed) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keys/current" {
			fake.writes.Add(1)
			http.NotFound(w, r)
			return
		}
		answer := answers[min(int(fake.lookups.Add(1)), len(answers))-1]
		if answer == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"userID":`+answer+`}`)
	}))
	t.Cleanup(srv.Close)
	old := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	t.Cleanup(func() { zoteroWebAPIBase = old })
	return fake
}

// The library compared is the one the write client resolved, once, for the
// writes it performs: the key's owner behind the desktop base.
func TestImportApplyChecksTheLibraryOfTheWriteClient(t *testing.T) {
	applyMode := func(t *testing.T, mode, path string) error {
		t.Helper()
		_, _, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1, yes: true, allowZoteroCloud: true}, []string{"--attach-mode", mode, path})
		return err
	}
	apply := func(t *testing.T, path string) error { return applyMode(t, "linked-file", path) }
	pdf := writeUploadFixture(t, "attach.pdf", []byte(uploadFixturePDF))
	t.Run("key owner is another account", func(t *testing.T) {
		isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "")
		t.Setenv("ZOTERO_API_KEY", "owner-222-key")
		fake := keyOwnerServer(t, "222")
		err := apply(t, writeImportApplyTestManifest(t, boundImportManifest()))
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/222") || fake.lookups.Load() != 1 || fake.writes.Load() != 0 {
			t.Fatalf("apply = %v after %d lookups and %d writes, want usage exit 2 naming users/222 and no write", err, fake.lookups.Load(), fake.writes.Load())
		}
	})
	t.Run("key owner is the manifest's account", func(t *testing.T) {
		isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "")
		t.Setenv("ZOTERO_API_KEY", "owner-111-key")
		fake := keyOwnerServer(t, "111")
		// Attach and skip only: the attach writes through the fake.
		m := boundImportManifest()
		m.Entries = m.Entries[1:]
		m.Entries[0].Path = pdf
		err := apply(t, writeImportApplyTestManifest(t, m))
		if err != nil && strings.Contains(err.Error(), "resolved against library") || fake.writes.Load() == 0 {
			t.Fatalf("apply = %v with %d writes, want the writes attempted", err, fake.writes.Load())
		}
	})
	t.Run("desktop base names a group, writes reach that group", func(t *testing.T) {
		isolateImportWriteEnv(t, "http://localhost:23119/api/groups/42", "")
		t.Setenv("ZOTERO_API_KEY", "owner-333-key")
		fake := keyOwnerServer(t, "333")
		m := boundImportManifest()
		m.Library = "groups/42"
		// Attach and skip only: the attach writes through the fake. A group
		// takes no linked files.
		m.Entries = m.Entries[1:]
		m.Entries[0].Path = pdf
		err := applyMode(t, "stored", writeImportApplyTestManifest(t, m))
		if err != nil && strings.Contains(err.Error(), "resolved against library") || fake.writes.Load() == 0 {
			t.Fatalf("apply = %v with %d writes, want the writes attempted in groups/42", err, fake.writes.Load())
		}
		// A manifest of the key owner's library no longer matches.
		m.Library = "users/333"
		writes := fake.writes.Load()
		err = applyMode(t, "stored", writeImportApplyTestManifest(t, m))
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "groups/42") || fake.writes.Load() != writes {
			t.Fatalf("apply = %v, want usage exit 2 naming groups/42 and no write", err)
		}
	})
	// A failed resolution is the write path's own error: no check that warns
	// and a second resolution that writes wherever it lands.
	t.Run("resolution fails, a retry would succeed", func(t *testing.T) {
		isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "")
		t.Setenv("ZOTERO_API_KEY", "flaky-key")
		fake := keyOwnerServer(t, "", "222")
		err := apply(t, writeImportApplyTestManifest(t, boundImportManifest()))
		if ExitCode(err) != 4 || fake.lookups.Load() != 1 || fake.writes.Load() != 0 {
			t.Fatalf("apply = %v after %d lookups and %d writes, want the route's auth error and no write", err, fake.lookups.Load(), fake.writes.Load())
		}
	})
}

// Create entries name no object of the library they were resolved against,
// so a create-only manifest applies anywhere; collection keys and skips
// decided against the library are library-relative wherever they sit.
func TestImportApplyLibraryRelativeContent(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "111")
	group := &rootFlags{asJSON: true, maxChanges: -1, group: "123"}
	create := boundImportManifest().Entries[0]
	cases := []struct {
		name    string
		edit    func(*importManifest)
		refused bool
	}{
		{name: "create only", edit: func(m *importManifest) { m.Entries = m.Entries[:1] }},
		{name: "item payload names a collection", refused: true, edit: func(m *importManifest) {
			entry := create
			entry.Item = map[string]any{"itemType": "journalArticle", "title": "Created Paper", "collections": []any{"ABCD2345"}}
			m.Entries = []importManifestEntry{entry}
		}},
		{name: "manifest default collection", refused: true, edit: func(m *importManifest) {
			m.Entries, m.Collection = m.Entries[:1], "ABCD2345"
		}},
		{name: "library title skip", refused: true, edit: func(m *importManifest) {
			m.Entries = append(m.Entries[:1], importManifestEntry{Classification: "new", Action: "skip", Status: "resolved", Title: "Known", LibraryMatch: "title"})
		}},
		{name: "skip of a duplicate within the manifest", edit: func(m *importManifest) {
			m.Entries = append(m.Entries[:1], importManifestEntry{Classification: "new", Action: "skip", Status: "resolved", Title: "Twice", Note: "duplicate of another candidate in this manifest"})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := boundImportManifest()
			tc.edit(&m)
			env, stderr, err := runImportApplyTestCmdWithFlags(t, group, []string{writeImportApplyTestManifest(t, m)})
			if tc.refused {
				if ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/111") {
					t.Fatalf("apply for groups/123 = %v, want usage exit 2", err)
				}
				return
			}
			if err != nil || env.Plan.Summary.Planned != 1 {
				t.Fatalf("apply for groups/123 = %+v, %v; stderr=%s", env.Plan.Summary, err, stderr)
			}
		})
	}
}

// --to replaces the manifest default, so a default that names a collection of
// another library no longer travels; entry-level keys still do.
func TestImportApplyToReplacesTheManifestDefaultBeforeTheCheck(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "111")
	m := boundImportManifest()
	m.Entries, m.Collection = m.Entries[:1], "ABCD2345"
	path := writeImportApplyTestManifest(t, m)
	group := &rootFlags{asJSON: true, maxChanges: -1, group: "123"}
	_, _, err := runImportApplyTestCmdWithFlags(t, group, []string{"--to", "BCDE3456", path})
	// The library check passes; the destination check then needs a mirror.
	if err == nil || strings.Contains(err.Error(), "resolved against library") || !strings.Contains(err.Error(), "BCDE3456") {
		t.Fatalf("apply --to = %v, want the library check passed and the --to destination checked", err)
	}
	m.Entries[0].Collection = "CDEF4567"
	path = writeImportApplyTestManifest(t, m)
	if _, _, err := runImportApplyTestCmdWithFlags(t, group, []string{"--to", "BCDE3456", path}); ExitCode(err) != 2 {
		t.Fatalf("apply --to with an entry collection = %v, want usage exit 2", err)
	}
}

// The desktop connector saves into whatever account desktop is signed in to,
// which nothing zotio holds proves: the mirror's library is not evidence of
// it, so connector saves are neither refused nor warned about.
func TestImportApplyLeavesConnectorSavesUnchecked(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "")
	oldPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error { return nil }
	t.Cleanup(func() { connectorPing = oldPing })
	seedIdentityMirror(t, `{"key":"BCDE3456","version":1,"library":{"type":"user","id":111},"data":{"key":"BCDE3456","itemType":"book"}}`)
	seedIdentityCollection(t, "ABCD2345")
	m := boundImportManifest()
	m.Entries = m.Entries[:1]
	m.Collection = "ABCD2345"
	m.Library = "users/222"
	path := writeImportApplyTestManifest(t, m)
	env, _, err := runImportApplyTestCmd(t, []string{"--fetch-pdf", path})
	if err != nil || len(env.Warnings) != 0 || len(env.Plan.Operations) == 0 {
		t.Fatalf("connector save of a users/222 manifest beside a users/111 mirror = %+v (warnings %q), %v; want the preview", env.Plan, env.Warnings, err)
	}
}

func seedIdentityCollection(t *testing.T, key string) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","name":"Inbox"}}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("collections", "", 1); err != nil {
		t.Fatal(err)
	}
}

// A legacy manifest's warning travels in the JSON envelope, which stays one
// parseable document.
func TestImportApplyLegacyManifestWarnsOnce(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "111")
	path := writeImportApplyTestManifest(t, importApplyTestManifest())
	env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1, group: "123"}, []string{path})
	if err != nil || env.Plan.Summary.Planned == 0 {
		t.Fatalf("legacy preview = %+v, %v; stderr=%s", env.Plan.Summary, err, stderr)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "not bound to a library") || !strings.Contains(env.Warnings[0], "import resolve") {
		t.Fatalf("envelope warnings = %q, want one binding warning naming import resolve", env.Warnings)
	}

	m := importApplyTestManifest()
	m.Entries = m.Entries[:1]
	createOnly := writeImportApplyTestManifest(t, m)
	if env, _, err := runImportApplyTestCmd(t, []string{createOnly}); err != nil || len(env.Warnings) != 0 {
		t.Fatalf("legacy create-only preview: %v, warnings %q; want none", err, env.Warnings)
	}
}

// A refresh keeps the attach and duplicate entries and adds matches read from
// the local mirror, so a bound manifest stays bound only when the library it
// reads is the bound one: another known library is refused, and an unknown
// one leaves the manifest unbound with a warning.
func TestImportResolveRefreshChecksAndStampsTheLibrary(t *testing.T) {
	run := func(t *testing.T, flags *rootFlags, path string) (importManifest, string, error) {
		t.Helper()
		cmd := newImportResolveCmd(flags)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{path})
		var out, stderr bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		var got importManifest
		if out.Len() > 0 {
			if decodeErr := json.Unmarshal(out.Bytes(), &got); decodeErr != nil {
				t.Fatalf("decode manifest %q: %v", out.String(), decodeErr)
			}
		}
		return got, stderr.String(), err
	}
	setup := func(t *testing.T) string {
		t.Helper()
		isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "111")
		return writeImportApplyTestManifest(t, boundImportManifest())
	}
	t.Run("explicit other library", func(t *testing.T) {
		if _, _, err := run(t, &rootFlags{group: "123"}, setup(t)); ExitCode(err) != 2 {
			t.Fatalf("refresh for another library: %v, want usage exit 2", err)
		}
	})
	t.Run("unknown library", func(t *testing.T) {
		got, stderr, err := run(t, &rootFlags{}, setup(t))
		if err != nil || got.Library != "" || !strings.Contains(stderr, "without a library binding") {
			t.Fatalf("refresh with no mirror evidence = %q, %v; stderr=%q; want it unbound with a warning", got.Library, err, stderr)
		}
	})
	t.Run("mirror of the bound library", func(t *testing.T) {
		path := setup(t)
		seedResolveMirror(t, 111)
		if got, stderr, err := run(t, &rootFlags{}, path); err != nil || got.Library != "users/111" {
			t.Fatalf("refresh for the same library = %q, %v; stderr=%q; want users/111", got.Library, err, stderr)
		}
	})
	t.Run("mirror of another library", func(t *testing.T) {
		path := setup(t)
		seedResolveMirror(t, 555)
		if _, _, err := run(t, &rootFlags{}, path); ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/555") {
			t.Fatalf("refresh reading users/555: %v, want usage exit 2 naming it", err)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "111")
		legacy := writeImportApplyTestManifest(t, importApplyTestManifest())
		if got, _, err := run(t, &rootFlags{}, legacy); err != nil || got.Library != "" {
			t.Fatalf("legacy refresh = %q, %v; want it left unbound", got.Library, err)
		}
	})
}

// seedResolveMirror mirrors one library item with a PDF, DOI 10.1234/dup, in
// the library userID names (0: synced before desktop signed in).
func seedResolveMirror(t *testing.T, userID int) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	library := fmt.Sprintf(`"library":{"type":"user","id":%d}`, userID)
	items := []json.RawMessage{
		json.RawMessage(`{"key":"DUPK2345",` + library + `,"version":1,"data":{"key":"DUPK2345","itemType":"journalArticle","title":"Known Paper","DOI":"10.1234/dup"}}`),
		json.RawMessage(`{"key":"DUPA2345",` + library + `,"version":1,"data":{"key":"DUPA2345","itemType":"attachment","parentItem":"DUPK2345","contentType":"application/pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatal(err)
	}
}

// The default desktop flow: import resolve on a directory yields a new item
// and a duplicate skip; a connector apply on the same desktop library goes
// ahead, both before the mirror records numeric library IDs (unbound
// manifest, one warning) and after (bound manifest, no warning). No Web
// account, key or connector is needed to check it.
func TestImportResolveThenConnectorApplyOnTheSameDesktopLibrary(t *testing.T) {
	for _, userID := range []int{0, 555} {
		t.Run(fmt.Sprintf("library id %d", userID), func(t *testing.T) {
			isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "")
			seedResolveMirror(t, userID)
			dir := t.TempDir()
			for _, name := range []string{"10.1234%2Fdup.pdf", "10.1234%2Fnew.pdf"} {
				if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			withBase(t, &enrichCrossRefBase, importResolveCrossRefWorkServer(t, "New Paper", "10.1234/new").URL)
			resolve := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
			resolve.SilenceErrors, resolve.SilenceUsage = true, true
			resolve.SetArgs([]string{dir})
			var out bytes.Buffer
			resolve.SetOut(&out)
			resolve.SetErr(&bytes.Buffer{})
			if err := resolve.Execute(); err != nil {
				t.Fatalf("import resolve: %v", err)
			}
			var m importManifest
			if err := json.Unmarshal(out.Bytes(), &m); err != nil {
				t.Fatal(err)
			}
			wantLibrary := ""
			if userID != 0 {
				wantLibrary = fmt.Sprintf("users/%d", userID)
			}
			if m.Library != wantLibrary || len(m.Entries) != 2 {
				t.Fatalf("manifest = %+v, want two entries bound to %q", m, wantLibrary)
			}
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1, via: "connector"}, []string{"--attach-mode", "stored", path})
			if err != nil || len(env.Plan.Operations) != 2 {
				t.Fatalf("connector apply preview = %+v, %v; stderr=%s", env.Plan, err, stderr)
			}
			wantWarnings := 0
			if userID == 0 {
				wantWarnings = 1
			}
			if len(env.Warnings) != wantWarnings {
				t.Fatalf("warnings = %q, want %d", env.Warnings, wantWarnings)
			}
		})
	}
}

// A library warning of import resolve reaches stderr even when stdout is
// redirected to a file, and stdout stays one JSON manifest.
func TestImportResolveWarnsOnStderrWhenStdoutIsAFile(t *testing.T) {
	isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "777")
	seedResolveMirror(t, 555)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "10.1234%2Fdup.pdf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	withBase(t, &enrichCrossRefBase, importResolveCrossRefWorkServer(t, "New Paper", "10.1234/new").URL)
	resolve := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	resolve.SilenceErrors, resolve.SilenceUsage = true, true
	resolve.SetArgs([]string{dir})
	var out, stderr bytes.Buffer
	resolve.SetOut(&out)
	resolve.SetErr(&stderr)
	if err := resolve.Execute(); err != nil {
		t.Fatalf("import resolve: %v", err)
	}
	var m importManifest
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("stdout %q is not one JSON manifest: %v", out.String(), err)
	}
	if !strings.Contains(stderr.String(), "warning: ") || !strings.Contains(stderr.String(), "users/555") {
		t.Fatalf("stderr = %q, want the library warning naming the mirror's users/555", stderr.String())
	}
}

// A batch of connector recognition and duplicate skips writes nothing through
// the Web API: it resolves no Web account, sends no keys/current, and a key
// the Web API refuses does not fail it.
func TestImportApplyConnectorOnlyBatchNeedsNoWebAccount(t *testing.T) {
	isolateImportWriteEnv(t, "http://localhost:23119/api/users/0", "")
	t.Setenv("ZOTERO_API_KEY", "refused-key")
	allowed := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(allowed) })
	var lookups atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })
	oldPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error { return nil }
	t.Cleanup(func() { connectorPing = oldPing })
	seedResolveMirror(t, 111)

	duplicate := importManifestEntry{Path: "/tmp/dup.pdf", Classification: "duplicate", Action: "skip", Status: "resolved", MatchedKey: "DUPK2345", Title: "Known Paper"}
	scan := writeUploadFixture(t, "scan.pdf", []byte("%PDF-1.4\nscan\n%%EOF"))
	recognize := importManifestEntry{Path: scan, Classification: "unidentified", Action: "recognize", Status: "unresolved"}
	hybrid := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Library: "users/111", Entries: []importManifestEntry{recognize, duplicate}})
	if env, stderr, err := runImportApplyTestCmd(t, []string{hybrid}); err != nil || len(env.Plan.Operations) != 2 {
		t.Fatalf("recognize and skip preview = %+v, %v; stderr=%s", env.Plan, err, stderr)
	}
	duplicates := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Library: "users/111", Entries: []importManifestEntry{duplicate}})
	env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1, yes: true}, []string{duplicates})
	if err != nil || env.Result == nil || env.Result.Summary.NoOp != 1 {
		t.Fatalf("duplicate-only apply = %+v, %v; stderr=%s", env, err, stderr)
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("keys/current was asked %d times, want none", got)
	}
}

// The create route is probed once: the save session and every entry use
// that route even when desktop stops answering afterwards, so no entry falls
// over to the Web API mid-run.
func TestImportApplyPinsTheProbedCreateRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	titles := []string{"Paper A", "Paper B", "Paper C"}
	md5ByTitle := map[string]string{}
	var entries []importManifestEntry
	dir := ""
	for i, title := range titles {
		pdf := writeUploadFixture(t, fmt.Sprintf("paper-%d.pdf", i), []byte("%PDF-1.4\n"+title+"\n%%EOF"))
		sum, err := fileMD5(pdf)
		if err != nil {
			t.Fatal(err)
		}
		md5ByTitle[title] = sum
		dir = filepath.Dir(pdf)
		entries = append(entries, importManifestEntry{
			Path: pdf, Action: "create", Status: "resolved", Title: title,
			Item: map[string]any{"itemType": "journalArticle", "title": title},
		})
	}
	fake := startImportApplySessionFake(t, "", md5ByTitle)
	var pings atomic.Int64
	oldPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		if pings.Add(1) > 1 {
			return errors.New("desktop stopped answering")
		}
		return nil
	}
	t.Cleanup(func() { connectorPing = oldPing })
	manifestPath := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Dir: dir, Entries: entries})
	flags := &rootFlags{
		asJSON: true, yes: true, timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 3 || fake.savedItems != 3 {
		t.Fatalf("apply = %+v, %v (saved %d); want all three saved through the probed connector route", env.Result, err, fake.savedItems)
	}
	if got := pings.Load(); got != 1 {
		t.Fatalf("connector probed %d times, want once", got)
	}
}

// A manifest a Web-only setup or a group run resolved applies to that library.
func TestImportManifestRoundTrips(t *testing.T) {
	for name, tc := range map[string]struct {
		base, library string
		flags         rootFlags
	}{
		"web only": {base: "https://api.zotero.org/users/111", library: "users/111"},
		"group":    {base: "http://localhost:23119/api/users/0", library: "groups/123", flags: rootFlags{group: "123"}},
	} {
		t.Run(name, func(t *testing.T) {
			isolateLibraryIdentityEnv(t, tc.base, "")
			m := importApplyTestManifest()
			cmd := newImportResolveCmd(&tc.flags)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Entries: m.Entries[:1]})})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			var refreshed importManifest
			if err := json.Unmarshal(out.Bytes(), &refreshed); err != nil || refreshed.Library != tc.library {
				t.Fatalf("refreshed library = %q (%v), want %s", refreshed.Library, err, tc.library)
			}
			// The resolved library's attach and duplicate decisions apply there.
			refreshed.Entries = m.Entries
			flags := tc.flags
			flags.asJSON, flags.maxChanges = true, -1
			env, stderr, err := runImportApplyTestCmdWithFlags(t, &flags, []string{writeImportApplyTestManifest(t, refreshed)})
			if err != nil || env.Plan.Summary.Planned == 0 || len(env.Warnings) != 0 {
				t.Fatalf("apply = %+v (warnings %q), %v; stderr=%s", env.Plan.Summary, env.Warnings, err, stderr)
			}
		})
	}
}

// An action import apply does not know would drop the entry without a word.
func TestReadImportManifestRefusesUnknownAction(t *testing.T) {
	for _, action := range []string{"Create", "", "delete"} {
		body := fmt.Sprintf(`{"schema_version":2,"entries":[{"action":"skip"},{"action":%q,"status":"resolved"}]}`, action)
		_, err := readImportManifest("-", strings.NewReader(body))
		if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "entry 2") {
			t.Errorf("action %q: err = %v, want a usage error naming entry 2", action, err)
		}
	}
}
