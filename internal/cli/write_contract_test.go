// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The write-safety contract, asserted over the capability registry itself.
// Every registry entry that writes the library (or names no single write
// plane) needs a row here or a stated exemption, so a new command cannot join
// the CLI without passing the preview, apply, precondition, journal and gate
// checks below.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// writeContractRow drives one registry command through the real root command.
type writeContractRow struct {
	path string
	// args follow the command path. "{dir}" is the row's temp directory.
	args  []string
	stdin string
	// files are written into "{dir}" before the run.
	files map[string]string
	// setup prepares state that needs the live fixture and may return extra
	// arguments.
	setup func(t *testing.T, w *writeContractWorld) []string
	// publicProviders redirects the provider URLs that are constants to the
	// fixture.
	publicProviders bool
	// unjournaled states why an apply of this command records no journal
	// entry. The row then requires zero entries, so it fails once that changes.
	unjournaled string
	// reversible marks a route of a destructive command that needs no
	// --allow-destructive.
	reversible bool
	// operation, when set, is the operation the journal entry must name.
	operation string
}

// writeContractExemptions names library-writing commands that have no row.
// Each value is the concrete reason.
var writeContractExemptions = map[string]string{
	// The import_pdf tests cover its preview, saves and duplicate attach.
	"import pdf": "needs the desktop connector's recognition endpoint",
	// The command runs only against the desktop local API, which is
	// recognized by port 23119, so this fixture cannot serve it.
	// TestSearchesMaterializeSeparatesMembershipReadsFromApplyWrites covers
	// preview, dry run and the versioned apply,
	// TestSearchesMaterializeCollectionPaginationAndChangeCap the change cap,
	// and TestSearchesMaterializeRefresh the journaled run.
	"searches materialize": "needs a desktop local API base URL on port 23119",
}

const writeContractMarker = "zotio-write-0123456789abcdef0123456789abcdef"

func writeContractRows() []writeContractRow {
	const note = "---\nzotero_key: ITEMAAA2\ncitekey: smith2024\n---\n\n## Notes\n" + vaultNotesBegin + "\nlocal notes\n" + vaultNotesEnd + "\n"
	boundNote := note + stateComment(pushState{Schema: 1, NoteKey: "NQTEAAA2", NoteVersion: 1, SourceHash: "stale", RemoteHash: "stale", Renderer: vaultRenderer}) + "\n"
	return []writeContractRow{
		{path: "attachments add", args: []string{"ITEMBBB2", "{dir}/paper.pdf"}, files: map[string]string{"paper.pdf": "%PDF-1.4\nfixture\n"}},
		{path: "attachments strip-write-markers"},
		{path: "collections create", args: []string{"--name", "Gamma"}},
		{path: "collections delete", args: []string{"CQLLBBB2"}},
		{path: "collections move", args: []string{"CQLLBBB2", "--to", "CQLLAAA2"}},
		{path: "collections update", args: []string{"CQLLBBB2", "--name", "Renamed"}, operation: "collections.update"},
		{path: "creators audit fix"},
		{path: "creators rename", args: []string{"--from", "John Smith", "--to", "Jane Smith"}},
		{path: "import", args: []string{"items", "--input", "-"}, stdin: `{"itemType":"book","title":"From JSONL"}` + "\n"},
		{path: "import apply", args: []string{"{dir}/manifest.json"}, files: map[string]string{
			"manifest.json": `{"schema_version":1,"entries":[{"path":"/fixture/new.pdf","classification":"new","action":"create","status":"resolved","item":{"itemType":"journalArticle","title":"From manifest"}}]}`,
		}},
		{path: "import arxiv", args: []string{"2101.00001"}},
		{path: "import doi", args: []string{"10.5555/imported"}},
		{path: "import file", args: []string{"{dir}/refs.bib"}, files: map[string]string{"refs.bib": "@article{k, title={From BibTeX}, year={2024}}\n"}},
		{path: "import isbn", args: []string{"9780306406157"}},
		{path: "import pmid", args: []string{"12345"}},
		{path: "import snapshot", setup: func(t *testing.T, w *writeContractWorld) []string {
			file := filepath.Join(w.dir, "snapshot.jsonl")
			if out, err := w.run("", "export", "snapshot", "--output", file); err != nil {
				t.Fatalf("export snapshot: %v\n%s", err, out)
			}
			w.server.retitle("ITEMAAA2", "Changed after the snapshot")
			return []string{file}
		}},
		{path: "import url", args: []string{"{url}/page"}},
		{path: "items add-to-collection", args: []string{"ITEMBBB2", "--collection-name", "Alpha"}},
		{path: "items create", args: []string{"--items", `[{"itemType":"book","title":"Created"}]`}},
		// --permanent is the destructive route; the default only trashes.
		{path: "items delete", args: []string{"ITEMBBB2", "--permanent"}},
		{path: "items delete", args: []string{"ITEMBBB2"}, reversible: true, operation: "items.delete"},
		{path: "items duplicates resolve"},
		{path: "items enrich", args: []string{"--missing-abstract", "--keys", "ITEMAAA2"}},
		{path: "items move", args: []string{"ITEMBBB2", "--to", "CQLLAAA2"}},
		{path: "items new", args: []string{"--item-type", "book", "--field", "title=Templated"}},
		{path: "items preprint-check fix", publicProviders: true},
		{path: "items restore", args: []string{"TRSHAAA2"}},
		{path: "items tags add", args: []string{"--tag", "fresh", "ITEMBBB2"}},
		{path: "items tags remove", args: []string{"--tag", "ml", "ITEMAAA2"}},
		{path: "items trash empty"},
		{path: "items update", args: []string{"ITEMBBB2", "--title", "Updated"}, operation: "items.update"},
		{path: "journal undo", setup: func(t *testing.T, w *writeContractWorld) []string {
			out, err := w.run("", "items", "tags", "add", "--tag", "undo-me", "ITEMBBB2", "--yes", "--json")
			if err != nil {
				t.Fatalf("seed run for undo: %v\n%s", err, out)
			}
			entries := w.journal(t)
			if len(entries) != 1 {
				t.Fatalf("seed run for undo journaled %d entries, want 1", len(entries))
			}
			return []string{entries[0].RunID}
		}},
		{path: "reading-list add", args: []string{"ITEMBBB2"}},
		{path: "reading-list done", args: []string{"ITEMAAA2"}},
		{path: "reading-list start", args: []string{"ITEMAAA2"}},
		{path: "tags audit fix"},
		{path: "tags delete", args: []string{"ml"}},
		{path: "tags prune", args: []string{"--automatic"}},
		{path: "tags rename", args: []string{"--from", "ml", "--to", "machine-learning"}},
		{path: "vault push", args: []string{"--vault", "{dir}"}, files: map[string]string{"smith2024.md": note},
			unjournaled: "vault push writes the note outside runMutation; its record is the state comment in the vault file"},
		{path: "vault resolve", args: []string{"smith2024", "--keep-vault", "--vault", "{dir}"}, files: map[string]string{"smith2024.md": boundNote},
			unjournaled: "vault resolve writes the note outside runMutation; its record is the state comment in the vault file"},
		{path: "workflow run", args: []string{"{dir}/workflow.json"}, files: map[string]string{
			"workflow.json": `{"steps":[{"name":"purge","args":["items","delete","ITEMBBB2","--permanent","--allow-destructive"]}]}`,
		}},
	}
}

// Every command that writes the library has a row or an exemption, and neither
// outlives its command. A write with no write_target counts: that is what the
// annotation default gives a new command nobody classified.
func TestWriteContractCoversRegistry(t *testing.T) {
	registry := map[string]bool{}
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		if entry.Operation != "write" {
			continue
		}
		switch entry.WriteTarget {
		case "web_api", "desktop_connector", "":
			registry[entry.Path] = true
		}
	}
	rows := map[string]bool{}
	for _, row := range writeContractRows() {
		rows[row.path] = true
	}
	for path := range registry {
		if !rows[path] && writeContractExemptions[path] == "" {
			t.Errorf("%q writes the library and has no write-contract row or exemption reason", path)
		}
	}
	for path := range rows {
		if !registry[path] {
			t.Errorf("write-contract row %q names no registered library-writing command", path)
		}
		if _, ok := writeContractExemptions[path]; ok {
			t.Errorf("%q has both a row and an exemption", path)
		}
	}
	for path, reason := range writeContractExemptions {
		if reason == "" || !registry[path] {
			t.Errorf("write-contract exemption %q needs a reason and a registered library-writing command", path)
		}
	}
}

func TestWriteContract(t *testing.T) {
	entries := map[string]capabilityEntry{}
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		entries[entry.Path] = entry
	}
	writeContractIsolate(t)

	for _, row := range writeContractRows() {
		entry, ok := entries[row.path]
		if !ok {
			continue // TestWriteContractCoversRegistry reports it.
		}
		var allow []string
		destructive := entry.Destructive && !row.reversible
		if destructive {
			allow = []string{"--allow-destructive"}
		}
		t.Run(row.path, func(t *testing.T) {
			for _, preview := range []struct {
				name string
				args []string
			}{
				{name: "preview"},
				{name: "dry run", args: []string{"--yes", "--dry-run"}},
			} {
				t.Run(preview.name, func(t *testing.T) {
					w, args := newWriteContractWorld(t, row)
					// With the opt-in, so the gate does not hide a preview
					// that writes.
					out, err := w.run(row.stdin, append(append(args, preview.args...), allow...)...)
					if err != nil {
						t.Errorf("exit: %v\n%s", err, out)
					}
					w.wantUntouched(t, out)
				})
			}
			t.Run("apply", func(t *testing.T) {
				w, args := newWriteContractWorld(t, row)
				out, err := w.run(row.stdin, append(append(args, "--yes"), allow...)...)
				if err != nil {
					t.Errorf("exit: %v\n%s", err, out)
				}
				writes, violations := w.server.recorded()
				if len(writes) == 0 {
					t.Errorf("sent no mutating request\n%s", out)
				}
				if len(violations) != 0 {
					t.Errorf("writes without a current precondition: %q", violations)
				}
				added := w.journal(t)[w.seeded:]
				if row.unjournaled != "" {
					if len(added) != 0 {
						t.Errorf("journaled %d entries, but the row says: %s", len(added), row.unjournaled)
					}
				} else if len(added) != 1 || added[0].Summary.Applied < 1 {
					t.Errorf("journal entries added = %+v, want one with applied >= 1\nrequests: %q\n%s", added, writes, out)
				} else if row.operation != "" && added[0].Operation != row.operation {
					t.Errorf("journal operation = %q, want %q", added[0].Operation, row.operation)
				}
			})
			if destructive {
				t.Run("no destructive opt-in", func(t *testing.T) {
					w, args := newWriteContractWorld(t, row)
					out, err := w.run(row.stdin, append(args, "--yes")...)
					if err == nil {
						t.Errorf("exit 0, want a refusal\n%s", out)
					}
					w.wantUntouched(t, out)
				})
			}
			t.Run("max changes zero", func(t *testing.T) {
				w, args := newWriteContractWorld(t, row)
				out, err := w.run(row.stdin, append(append(args, "--yes", "--max-changes", "0"), allow...)...)
				if err == nil {
					t.Errorf("exit 0, want a refusal\n%s", out)
				}
				w.wantUntouched(t, out)
			})
		})
	}
}

// writeContractIsolate installs the production mutation hooks, keeps every
// provider and the Web API root off the network, and refuses any dial that
// leaves loopback or reaches Zotero desktop.
func writeContractIsolate(t *testing.T) {
	t.Helper()
	journal, outcome, mirror, purge := mutationJournalRecorder, mutationOutcomeRecorder, mirrorWriteThrough, mirrorPermanentDelete
	t.Cleanup(func() {
		mutationJournalRecorder, mutationOutcomeRecorder, mirrorWriteThrough, mirrorPermanentDelete = journal, outcome, mirror, purge
	})
	InstallRuntimeHooks()

	var mu sync.Mutex
	var escaped []string
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	dialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); err != nil || port == "23119" || host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			mu.Lock()
			escaped = append(escaped, addr)
			mu.Unlock()
			return nil, fmt.Errorf("write contract: refused dial to %s", addr)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	// The guarded external client dials through its own resolver.
	resolve, private := publicOutboundResolve, allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	publicOutboundResolve = func(_ context.Context, host string) ([]net.IPAddr, error) {
		mu.Lock()
		escaped = append(escaped, host)
		mu.Unlock()
		return nil, fmt.Errorf("write contract: refused to resolve %s", host)
	}
	saved := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		http.DefaultTransport = saved
		publicOutboundResolve = resolve
		allowPrivateOutboundForTests.Store(private)
		mu.Lock()
		defer mu.Unlock()
		if len(escaped) != 0 {
			t.Errorf("dials outside the fixture: %q", escaped)
		}
	})
}

type writeContractWorld struct {
	server *writeContractServer
	dir    string
	// seeded is the number of journal entries setup left behind.
	seeded int
}

// newWriteContractWorld builds a fresh HOME, mirror and fake Web API, then
// returns the row's full argument list without any gate flag.
func newWriteContractWorld(t *testing.T, row writeContractRow) (*writeContractWorld, []string) {
	t.Helper()
	w := &writeContractWorld{server: newWriteContractServer(), dir: t.TempDir()}
	srv := httptest.NewServer(w.server)
	t.Cleanup(srv.Close)
	w.server.url = srv.URL

	setMutationCLIEndpoint(t, srv.URL+"/users/1")
	t.Setenv("ZOTERO_USER_ID", "1")
	t.Setenv("ZOTERO_QUEUE_TAG", "")
	for _, base := range []*string{
		&zoteroWebAPIBase, &enrichCrossRefBase, &enrichDataCiteBase, &enrichUnpaywallBase,
		&enrichOpenAlexBase, &enrichSemanticScholarBase, &importPubMedBase, &importArxivBase,
		&importOpenLibraryBase, &crossrefRetractionBaseURL,
	} {
		withBase(t, base, srv.URL)
	}
	if row.publicProviders {
		fixture, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("parse fixture URL: %v", err)
		}
		next := http.DefaultTransport
		withDefaultTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "export.arxiv.org" || r.URL.Host == "api.crossref.org" {
				r = r.Clone(r.Context())
				r.URL.Scheme, r.URL.Host, r.Host = fixture.Scheme, fixture.Host, ""
			}
			return next.RoundTrip(r)
		}))
	}

	w.server.seedMirror(t)
	for name, content := range row.files {
		if err := os.WriteFile(filepath.Join(w.dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	args := strings.Fields(row.path)
	for _, arg := range row.args {
		args = append(args, strings.NewReplacer("{dir}", w.dir, "{url}", srv.URL).Replace(arg))
	}
	if row.setup != nil {
		args = append(args, row.setup(t, w)...)
		w.seeded = len(w.journal(t))
		w.server.forget()
	}
	return w, append(args, "--json")
}

// run executes the root command the way cmd/zotio does, in process.
func (w *writeContractWorld) run(stdin string, args ...string) (string, error) {
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetArgs(args)
	root.SetIn(strings.NewReader(stdin))
	var out, stderr bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&stderr)
	err := ExecuteRootInProcess(context.Background(), root)
	return "stdout: " + out.String() + "\nstderr: " + stderr.String(), err
}

func (w *writeContractWorld) journal(t *testing.T) []mutation.JournalEntry {
	t.Helper()
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil {
		t.Fatalf("list journal entries: %v", err)
	}
	return entries
}

func (w *writeContractWorld) wantUntouched(t *testing.T, out string) {
	t.Helper()
	if writes, _ := w.server.recorded(); len(writes) != 0 {
		t.Errorf("sent mutating requests %q\n%s", writes, out)
	}
	if added := len(w.journal(t)) - w.seeded; added != 0 {
		t.Errorf("journal entries added = %d, want 0", added)
	}
}

// writeContractObject is one item or collection of the fake library.
type writeContractObject struct {
	version int
	data    map[string]any
}

// writeContractServer is a stateful fake of the Web API and of the metadata
// providers. It refuses, and records, a library write with no current
// precondition.
type writeContractServer struct {
	url string

	mu          sync.Mutex
	version     int
	created     int
	items       map[string]*writeContractObject
	collections map[string]*writeContractObject
	writes      []string
	violations  []string
}

func newWriteContractServer() *writeContractServer {
	s := &writeContractServer{version: 100, items: map[string]*writeContractObject{}, collections: map[string]*writeContractObject{}}
	add := func(into map[string]*writeContractObject, version int, raw string) {
		var data map[string]any
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			panic(err)
		}
		key := data["key"].(string)
		data["version"] = version
		into[key] = &writeContractObject{version: version, data: data}
	}
	add(s.collections, 11, `{"key":"CQLLAAA2","name":"Alpha","parentCollection":false}`)
	add(s.collections, 12, `{"key":"CQLLBBB2","name":"Beta","parentCollection":false}`)
	add(s.items, 21, `{"key":"ITEMAAA2","itemType":"journalArticle","title":"Shared Title","DOI":"10.5555/dup","date":"2024","abstractNote":"","creators":[{"creatorType":"author","firstName":"John","lastName":"Smith"}],"tags":[{"tag":"ml"},{"tag":"to-read"},{"tag":"reading"},{"tag":"auto-only","type":1}],"collections":["CQLLAAA2"],"relations":{}}`)
	add(s.items, 22, `{"key":"ITEMBBB2","itemType":"journalArticle","title":"Shared Title","DOI":"10.5555/dup","creators":[{"creatorType":"author","firstName":"john","lastName":"smith"}],"tags":[{"tag":"ML"}],"collections":[],"relations":{}}`)
	add(s.items, 23, `{"key":"PREPAAA2","itemType":"preprint","title":"A Preprint","DOI":"","extra":"arXiv:2101.00001","url":"https://arxiv.org/abs/2101.00001","creators":[],"tags":[],"collections":[],"relations":{}}`)
	add(s.items, 24, `{"key":"TRSHAAA2","itemType":"book","title":"Trashed","deleted":1,"dateModified":"2020-01-01T00:00:00Z","creators":[],"tags":[],"collections":[],"relations":{}}`)
	add(s.items, 25, `{"key":"NQTEAAA2","itemType":"note","parentItem":"ITEMAAA2","note":"<p>remote notes</p>","tags":[],"relations":{}}`)
	add(s.items, 26, `{"key":"ATTAAAA2","itemType":"attachment","parentItem":"ITEMAAA2","linkMode":"imported_url","title":"PDF","contentType":"application/pdf","filename":"a.pdf","url":"https://example.org/a.pdf#`+writeContractMarker+`","tags":[],"relations":{}}`)
	return s
}

func (s *writeContractServer) seedMirror(t *testing.T) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	}()
	for resource, objects := range map[string]map[string]*writeContractObject{"items": s.items, "collections": s.collections} {
		var rows []json.RawMessage
		for _, key := range slices.Sorted(maps.Keys(objects)) {
			if objects[key].data["deleted"] != nil {
				continue
			}
			row, err := json.Marshal(s.render(key, objects[key]))
			if err != nil {
				t.Fatalf("marshal %s: %v", key, err)
			}
			rows = append(rows, row)
		}
		if _, _, err := db.UpsertBatch(resource, rows); err != nil {
			t.Fatalf("seed %s: %v", resource, err)
		}
		if err := db.SaveSyncState(resource, "", len(rows)); err != nil {
			t.Fatalf("mark %s synced: %v", resource, err)
		}
	}
}

func (s *writeContractServer) retitle(key, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version++
	s.items[key].version = s.version
	s.items[key].data["title"], s.items[key].data["version"] = title, s.version
}

func (s *writeContractServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes, s.violations = nil, nil
}

func (s *writeContractServer) recorded() (writes, violations []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes), slices.Clone(s.violations)
}

func (s *writeContractServer) render(key string, o *writeContractObject) map[string]any {
	return map[string]any{
		"key": key, "version": o.version, "data": o.data, "meta": map[string]any{},
		"library": map[string]any{"type": "user", "id": 1},
	}
}

func (s *writeContractServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/users/1"), "/"), "/")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		s.read(w, r, parts)
		return
	}
	s.write(w, r, parts, body)
}

func writeContractJSON(w http.ResponseWriter, value any) {
	_ = json.NewEncoder(w).Encode(value)
}

func (s *writeContractServer) read(w http.ResponseWriter, r *http.Request, parts []string) {
	q := r.URL.Query()
	w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
	switch path := strings.Join(parts, "/"); {
	case path == "keys/current":
		writeContractJSON(w, map[string]any{"userID": 1, "access": map[string]any{"user": map[string]any{"library": true, "write": true, "notes": true, "files": true}}})
	case path == "items/new":
		writeContractJSON(w, map[string]any{"itemType": q.Get("itemType"), "title": "", "creators": []any{}, "tags": []any{}, "collections": []any{}, "relations": map[string]any{}})
	case path == "query" || path == "api/query":
		_, _ = io.WriteString(w, `<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom"><entry><id>http://arxiv.org/abs/2101.00001</id><title>A Preprint</title><published>2021-01-01T00:00:00Z</published><author><name>Ada Lovelace</name></author><arxiv:doi>10.5555/published</arxiv:doi></entry></feed>`)
	case parts[0] == "works":
		writeContractJSON(w, map[string]any{"message": map[string]any{
			"DOI": strings.Join(parts[1:], "/"), "type": "journal-article", "title": []string{"Shared Title"},
			"container-title": []string{"Journal"}, "abstract": "An abstract.", "published": map[string]any{"date-parts": [][]int{{2024}}},
		}})
	case path == "esummary.fcgi":
		writeContractJSON(w, map[string]any{"result": map[string]any{"12345": map[string]any{"uid": "12345", "title": "From PubMed"}}})
	case path == "page":
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><head><title>From a page</title></head></html>`)
	case path == "api/books":
		writeContractJSON(w, map[string]any{q.Get("bibkeys"): map[string]any{"title": "From Open Library"}})
	case path == "items" || path == "items/top" || path == "items/trash":
		s.list(w, r, s.items, func(o *writeContractObject) bool {
			trashed := o.data["deleted"] != nil
			if path == "items/trash" {
				return trashed
			}
			return (!trashed || q.Get("includeTrashed") == "1") && (path != "items/top" || o.data["parentItem"] == nil)
		})
	case path == "collections" || path == "collections/top":
		s.list(w, r, s.collections, func(*writeContractObject) bool { return true })
	case path == "searches":
		writeContractJSON(w, []any{})
	case parts[0] == "searches" && len(parts) == 3:
		s.list(w, r, s.items, func(o *writeContractObject) bool { return o.data["key"] == "ITEMBBB2" })
	case parts[0] == "items" && len(parts) == 2:
		s.one(w, s.items, parts[1])
	case parts[0] == "items" && len(parts) == 3 && parts[2] == "children":
		s.list(w, r, s.items, func(o *writeContractObject) bool { return o.data["parentItem"] == parts[1] })
	case parts[0] == "collections" && len(parts) == 2:
		s.one(w, s.collections, parts[1])
	case parts[0] == "collections" && len(parts) >= 3 && parts[2] == "items":
		s.list(w, r, s.items, func(o *writeContractObject) bool {
			members, _ := o.data["collections"].([]any)
			return slices.Contains(members, any(parts[1]))
		})
	case parts[0] == "collections" && len(parts) == 3 && parts[2] == "collections":
		s.list(w, r, s.collections, func(o *writeContractObject) bool { return o.data["parentCollection"] == parts[1] })
	case path == "tags":
		var tags []map[string]any
		for _, o := range s.items {
			held, _ := o.data["tags"].([]any)
			for _, tag := range held {
				tags = append(tags, tag.(map[string]any))
			}
		}
		writeContractJSON(w, tags)
	default:
		http.NotFound(w, r)
	}
}

func (s *writeContractServer) one(w http.ResponseWriter, objects map[string]*writeContractObject, key string) {
	o, ok := objects[key]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Last-Modified-Version", strconv.Itoa(o.version))
	writeContractJSON(w, s.render(key, o))
}

func (s *writeContractServer) list(w http.ResponseWriter, r *http.Request, objects map[string]*writeContractObject, keep func(*writeContractObject) bool) {
	q := r.URL.Query()
	rows := []map[string]any{}
	versions := map[string]int{}
	for _, key := range slices.Sorted(maps.Keys(objects)) {
		o := objects[key]
		if !keep(o) {
			continue
		}
		if wanted := q.Get("itemKey"); wanted != "" && !slices.Contains(strings.Split(wanted, ","), key) {
			continue
		}
		if kind := q.Get("itemType"); kind != "" && !strings.HasPrefix(kind, "-") && o.data["itemType"] != kind {
			continue
		}
		if tag := q.Get("tag"); tag != "" {
			held, _ := o.data["tags"].([]any)
			if !slices.ContainsFunc(held, func(v any) bool { return v.(map[string]any)["tag"] == tag }) {
				continue
			}
		}
		if needle := q.Get("q"); needle != "" {
			raw, _ := json.Marshal(o.data)
			if !strings.Contains(strings.ToLower(string(raw)), strings.ToLower(needle)) {
				continue
			}
		}
		rows = append(rows, s.render(key, o))
		versions[key] = o.version
	}
	w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
	if q.Get("format") == "versions" {
		writeContractJSON(w, versions)
		return
	}
	start, _ := strconv.Atoi(q.Get("start"))
	rows = rows[min(start, len(rows)):]
	if limit, err := strconv.Atoi(q.Get("limit")); err == nil && limit > 0 {
		rows = rows[:min(limit, len(rows))]
	}
	writeContractJSON(w, rows)
}

// write applies one mutating request. The caller holds s.mu.
func (s *writeContractServer) write(w http.ResponseWriter, r *http.Request, parts []string, body []byte) {
	request := r.Method + " " + r.URL.RequestURI()
	s.writes = append(s.writes, request)
	refuse := func() {
		s.violations = append(s.violations, request+" If-Unmodified-Since-Version="+r.Header.Get("If-Unmodified-Since-Version"))
		http.Error(w, "precondition required", http.StatusPreconditionRequired)
	}
	header, headerErr := strconv.Atoi(r.Header.Get("If-Unmodified-Since-Version"))
	atLibrary := headerErr == nil && header == s.version

	// The file upload protocol: the storage POST carries no library
	// precondition; authorization and registration carry If-None-Match or
	// If-Match.
	if parts[0] == "storage" {
		w.WriteHeader(http.StatusCreated)
		return
	}
	if len(parts) == 3 && parts[0] == "items" && parts[2] == "file" {
		if r.Header.Get("If-None-Match") == "" && r.Header.Get("If-Match") == "" {
			refuse()
			return
		}
		if bytes.Contains(body, []byte("upload=")) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeContractJSON(w, map[string]any{"url": s.url + "/storage", "contentType": "application/pdf", "prefix": "", "suffix": "", "uploadKey": "upload-1"})
		return
	}

	var objects map[string]*writeContractObject
	switch parts[0] {
	case "items":
		objects = s.items
	case "collections":
		objects = s.collections
	case "tags":
		if r.Method != http.MethodDelete || !atLibrary {
			refuse()
			return
		}
		s.version++
		w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		refuse()
		return
	}

	switch {
	case r.Method == http.MethodPost && len(parts) == 1:
		var posted []map[string]any
		if err := json.Unmarshal(body, &posted); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		perObject, creates := true, true
		for _, data := range posted {
			version, has := data["version"].(float64)
			key, _ := data["key"].(string)
			current := 0
			if o := objects[key]; o != nil {
				current, creates = o.version, false
			}
			perObject = perObject && has && key != "" && int(version) == current
		}
		guardedCreate := creates && r.Header.Get("Zotero-Write-Token") != ""
		if !atLibrary && !perObject && !guardedCreate {
			refuse()
			return
		}
		s.version++
		success, successful := map[string]string{}, map[string]any{}
		for i, data := range posted {
			key, _ := data["key"].(string)
			if key == "" {
				s.created++
				key = "NEWKAAA" + strconv.Itoa(2+s.created%8)
			}
			o := objects[key]
			if o == nil {
				o = &writeContractObject{data: map[string]any{"tags": []any{}, "collections": []any{}}}
				objects[key] = o
			}
			maps.Copy(o.data, data)
			o.version, o.data["key"], o.data["version"] = s.version, key, s.version
			success[strconv.Itoa(i)] = key
			successful[strconv.Itoa(i)] = s.render(key, o)
		}
		w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
		writeContractJSON(w, map[string]any{"success": success, "successful": successful, "unchanged": map[string]any{}, "failed": map[string]any{}})
	case r.Method == http.MethodDelete && len(parts) == 1:
		if !atLibrary {
			refuse()
			return
		}
		s.version++
		for _, param := range []string{"itemKey", "collectionKey"} {
			for _, key := range strings.Split(r.URL.Query().Get(param), ",") {
				delete(objects, key)
			}
		}
		w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2:
		o := objects[parts[1]]
		if o == nil {
			http.NotFound(w, r)
			return
		}
		var patch map[string]any
		if r.Method != http.MethodDelete {
			if err := json.Unmarshal(body, &patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		inBody, hasBody := patch["version"].(float64)
		headerMatches := headerErr == nil && header == o.version
		bodyMatches := hasBody && int(inBody) == o.version
		if !headerMatches && !bodyMatches {
			refuse()
			return
		}
		s.version++
		if r.Method == http.MethodDelete {
			delete(objects, parts[1])
		} else {
			maps.Copy(o.data, patch)
			if deleted, ok := patch["deleted"]; ok && (deleted == false || deleted == float64(0)) {
				delete(o.data, "deleted")
			}
			o.version, o.data["version"] = s.version, s.version
		}
		w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
		w.WriteHeader(http.StatusNoContent)
	default:
		refuse()
	}
}
