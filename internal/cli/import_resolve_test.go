// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

// Directory resolve emits a reviewable create manifest with CrossRef item data.
func TestImportResolveDirectoryBuildsManifest(t *testing.T) {
	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "10.1234%2Fdemo.pdf")
	if err := os.WriteFile(pdfPath, nil, 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	// A second lookup could fail after the registry already returned a
	// complete record, leaving a title but no item to apply.
	served := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case served <- struct{}{}:
			_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["Resolved DOI Title"],"DOI":"10.1234/demo"}}`))
		default:
			http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	iprSeedSyncedLibrary(t)

	flags := &rootFlags{timeout: 5 * time.Second}
	cmd := newImportResolveCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{dir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve dir: %v", err)
	}

	var got importManifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	if got.SchemaVersion != importManifestSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", got.SchemaVersion, importManifestSchemaVersion)
	}
	if got.Dir != dir {
		t.Fatalf("dir = %q, want %q", got.Dir, dir)
	}
	if len(got.Entries) != 1 {
		t.Fatalf("entries = %d, want 1: %#v", len(got.Entries), got.Entries)
	}
	entry := got.Entries[0]
	abs, err := filepath.Abs(pdfPath)
	if err != nil {
		t.Fatalf("abs pdf: %v", err)
	}
	if entry.Path != abs {
		t.Fatalf("path = %q, want %q", entry.Path, abs)
	}
	if entry.Classification != "new" || entry.Action != "create" || entry.Status != "resolved" {
		t.Fatalf("entry classification/action/status = %q/%q/%q", entry.Classification, entry.Action, entry.Status)
	}
	if entry.IdentifierType != "doi" || entry.Identifier != "10.1234/demo" {
		t.Fatalf("entry identifier = %q:%q", entry.IdentifierType, entry.Identifier)
	}
	if entry.Title != "Resolved DOI Title" || entry.Item["title"] != entry.Title {
		t.Fatalf("entry item = %#v, want title", entry.Item)
	}
}

// TestImportResolveUnidentifiedEntryExplainsItself covers the papio field
// report of 2026-08-22 round 2, finding 2: a staged PDF with no extractable
// identifier produced an entry with no identifier, no item and an EMPTY note,
// which reads as a missing registry record rather than a failed extraction.
// The note branch that existed was unreachable - it sat under
// action == "create", which is only assigned once a DOI has been found.
func TestImportResolveUnidentifiedEntryExplainsItself(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "scan001.pdf"), []byte("no identifier here"), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	iprSeedSyncedLibrary(t)

	flags := &rootFlags{timeout: 5 * time.Second}
	cmd := newImportResolveCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{dir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve dir: %v", err)
	}

	var got importManifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	if len(got.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(got.Entries))
	}
	entry := got.Entries[0]
	if entry.Classification != "unidentified" || entry.Action != "recognize" || entry.Status != "unresolved" {
		t.Fatalf("classification/action/status = %q/%q/%q", entry.Classification, entry.Action, entry.Status)
	}
	if entry.Note == "" {
		t.Fatal("note is empty: an unresolved entry must say why it is unresolved")
	}
	// The note must name the extraction failure, not imply a missing record.
	if !strings.Contains(entry.Note, "filename") || !strings.Contains(entry.Note, "recognizer") {
		t.Errorf("note = %q, want it to name the failed extraction and the next step", entry.Note)
	}
}

// Manifest resolve refreshes unresolved DOI create entries in-place on stdout.
func TestImportResolveManifestRefreshesUnresolvedCreate(t *testing.T) {
	srv := importResolveCrossRefWorkServer(t, "Refreshed DOI Title", "10.1234/demo")
	withBase(t, &enrichCrossRefBase, srv.URL)

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	var manifest bytes.Buffer
	if err := writeImportManifest(&manifest, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Entries: []importManifestEntry{{
			Path:           "/tmp/paper.pdf",
			Classification: "new",
			Action:         "create",
			IdentifierType: "doi",
			Identifier:     "10.1234/demo",
			Status:         "unresolved",
			Note:           "previous failure",
		}},
	}); err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, manifest.Bytes(), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	flags := &rootFlags{timeout: 5 * time.Second}
	cmd := newImportResolveCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{manifestPath})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve manifest: %v", err)
	}

	var got importManifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	if len(got.Entries) != 1 {
		t.Fatalf("entries = %d, want 1: %#v", len(got.Entries), got.Entries)
	}
	entry := got.Entries[0]
	if entry.Status != "resolved" || entry.Note != "" {
		t.Fatalf("entry status/note = %q/%q", entry.Status, entry.Note)
	}
	if entry.Item == nil || entry.Item["title"] != "Refreshed DOI Title" {
		t.Fatalf("entry item = %#v, want refreshed title", entry.Item)
	}
}

func importResolveCrossRefWorkServer(t *testing.T, title, doi string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"type":  "journal-article",
				"title": []string{title},
				"DOI":   doi,
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestImportManifestFanoutPreservesSequentialOrderAndReportsErrors(t *testing.T) {
	const entryCount = 24
	const failingIndex = 7

	dir := t.TempDir()
	for i := range entryCount {
		name := fmt.Sprintf("10.5555%%2Forder-%02d.pdf", i)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("write fixture %d: %v", i, err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doi := strings.TrimPrefix(r.URL.Path, "/works/")
		var index int
		if _, err := fmt.Sscanf(doi, "10.5555/order-%02d", &index); err != nil {
			http.Error(w, "unexpected DOI "+doi, http.StatusBadRequest)
			return
		}
		// Reverse delays force completion order away from source order.
		time.Sleep(time.Duration(entryCount-index) * time.Millisecond)
		if index == failingIndex {
			http.Error(w, "mock registry failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"type":  "journal-article",
				"title": []string{fmt.Sprintf("Title %02d", index)},
				"DOI":   doi,
			},
		})
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	iprSeedSyncedLibrary(t)

	paths, err := listPDFs(dir, 0)
	if err != nil {
		t.Fatalf("list fixtures: %v", err)
	}
	idx := libraryDOIIndex{byDOI: map[string]libItem{}}
	httpClient := &http.Client{Timeout: 5 * time.Second}
	want := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           dir,
		Entries:       make([]importManifestEntry, 0, len(paths)),
	}
	for _, path := range paths {
		result, err := resolveImportManifestEntry(context.Background(), path, idx, httpClient)
		if err != nil {
			t.Fatalf("sequential reference %q: %v", path, err)
		}
		want.Entries = append(want.Entries, result.Entry)
	}

	flags := &rootFlags{timeout: 5 * time.Second}
	cmd := newImportResolveCmd(flags)
	cmd.SetContext(context.Background())
	got, gotErr := buildImportManifestFromDir(cmd, flags, dir, 0)
	if gotErr == nil {
		t.Fatal("fanout error was dropped")
	}
	failingPath := filepath.Join(dir, fmt.Sprintf("10.5555%%2Forder-%02d.pdf", failingIndex))
	if !strings.Contains(gotErr.Error(), failingPath) || !strings.Contains(gotErr.Error(), "HTTP 500") {
		t.Fatalf("fanout error = %q, want source path and provider failure", gotErr)
	}

	var wantJSON, gotJSON bytes.Buffer
	if err := writeImportManifest(&wantJSON, want); err != nil {
		t.Fatalf("encode sequential reference: %v", err)
	}
	if err := writeImportManifest(&gotJSON, got); err != nil {
		t.Fatalf("encode fanout result: %v", err)
	}
	if !bytes.Equal(gotJSON.Bytes(), wantJSON.Bytes()) {
		t.Fatalf("fanout manifest order differs from sequential reference\nwant:\n%s\ngot:\n%s", wantJSON.Bytes(), gotJSON.Bytes())
	}
	if got.Entries[failingIndex].Status != "unresolved" || !strings.Contains(got.Entries[failingIndex].Note, "HTTP 500") {
		t.Fatalf("failed entry = %#v, want unresolved status with the provider error", got.Entries[failingIndex])
	}
}

func TestProviderErrorBodyIsBoundedAndCannotReachTerminalUnsanitized(t *testing.T) {
	body := "\x1b]0;owned\x07" +
		strings.Repeat("x", providerErrorBodyLimit+1024) +
		"TAIL_SECRET"
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return externalHTTPTestResponse(req, http.StatusBadGateway, "", body), nil
	})

	var decoded map[string]any
	err := getCappedProviderJSON(
		context.Background(),
		&http.Client{Transport: transport},
		providerCrossRef,
		"https://8.8.8.8/provider",
		nil,
		&decoded,
	)
	if err == nil {
		t.Fatal("provider failure returned no error")
	}
	if len(err.Error()) > providerErrorBodyLimit+64 {
		t.Fatalf("provider error length = %d, want at most %d: %q", len(err.Error()), providerErrorBodyLimit+64, err)
	}
	if strings.Contains(err.Error(), "TAIL_SECRET") || !strings.Contains(err.Error(), "(truncated)") {
		t.Fatalf("provider error was not truncated before rendering: %q", err)
	}

	var stderr bytes.Buffer
	fmt.Fprintf(&stderr, "Error: %s\n", SanitizeForTerminal(err.Error()))
	if strings.ContainsAny(stderr.String(), "\x1b\x07") {
		t.Fatalf("terminal error contains an ANSI or OSC control byte: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "HTTP 502") {
		t.Fatalf("terminal error lost the useful HTTP status: %q", stderr.String())
	}
}

func TestImportResolveCancellationWritesNoPartialManifest(t *testing.T) {
	dir := t.TempDir()
	for i := range 40 {
		name := fmt.Sprintf("10.5555%%2Fcancel-%02d.pdf", i)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("write fixture %d: %v", i, err)
		}
	}

	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	iprSeedSyncedLibrary(t)

	ctx, cancel := context.WithCancel(context.Background())
	flags := &rootFlags{timeout: 30 * time.Second}
	cmd := newImportResolveCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{dir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})

	done := make(chan error, 1)
	go func() {
		done <- cmd.Execute()
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("import resolve did not start a provider request")
	}

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("import resolve error = %v, want context cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("import resolve did not stop after cancellation")
	}
	if out.Len() != 0 {
		t.Fatalf("cancelled import resolve wrote a partial manifest:\n%s", out.String())
	}
}

// An unreadable PDF is a failed input, not a PDF with no identifier: the
// manifest must not propose recognition, the run must fail, and repairing the
// file and resolving again must classify it normally.
func TestImportResolveUnreadablePDFReportsDegraded(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "unreadable.pdf")
	if err := os.Symlink(filepath.Join(dir, "missing.pdf"), broken); err != nil {
		t.Fatalf("create broken symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scan.pdf"), []byte("no identifier here"), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	iprSeedSyncedLibrary(t)

	resolve := func() (importManifest, error) {
		cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{dir})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		var m importManifest
		if out.Len() > 0 {
			if decodeErr := json.Unmarshal(out.Bytes(), &m); decodeErr != nil {
				t.Fatalf("decode manifest %q: %v", out.String(), decodeErr)
			}
		}
		return m, err
	}
	byBase := func(m importManifest, base string) importManifestEntry {
		for _, e := range m.Entries {
			if filepath.Base(e.Path) == base {
				return e
			}
		}
		t.Fatalf("no entry for %s in %+v", base, m.Entries)
		return importManifestEntry{}
	}

	m, err := resolve()
	if err == nil || !strings.Contains(err.Error(), broken) {
		t.Fatalf("err = %v, want a path-qualified read failure", err)
	}
	bad := byBase(m, "unreadable.pdf")
	if bad.Action == "recognize" || bad.Classification == "unidentified" || bad.Status != "unresolved" {
		t.Fatalf("unreadable entry = %+v, want no recognition proposal and unresolved status", bad)
	}
	if strings.Contains(bad.Note, "no DOI or arXiv ID found") || !strings.Contains(bad.Note, "could not read") {
		t.Fatalf("note = %q, want the read failure, not an identifier-absence claim", bad.Note)
	}
	if good := byBase(m, "scan.pdf"); good.Action != "recognize" {
		t.Fatalf("readable entry = %+v, want an ordinary recognize proposal", good)
	}

	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("no identifier here"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = resolve()
	if err != nil {
		t.Fatalf("resolve after repair: %v", err)
	}
	if fixed := byBase(m, "unreadable.pdf"); fixed.Classification != "unidentified" || fixed.Action != "recognize" {
		t.Fatalf("repaired entry = %+v, want reclassified as unidentified/recognize", fixed)
	}
}

// Re-resolving an edited manifest must classify its create entries against
// the library again. On 2026-12-06 five corrected DOIs stayed new/create
// although the library held them, so apply would have made five duplicates.
// The library stores DOIs in any case ("10.1007/bf03392100").
func TestImportResolveManifestReclassifiesEditedCreateAgainstLibrary(t *testing.T) {
	iprSeedSyncedLibrary(t)
	book := writeUploadFixture(t, "book.pdf", []byte(uploadFixturePDF))
	sum, err := fileMD5(book)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open seeded store: %v", err)
	}
	if _, _, err := db.UpsertBatchContext(context.Background(), "items", []json.RawMessage{
		json.RawMessage(`{"key":"BKPDF222","data":{"key":"BKPDF222","itemType":"attachment","title":"book.pdf","contentType":"application/pdf","md5":"` + sum + `"}}`),
		json.RawMessage(`{"key":"NNWIIM8C","data":{"key":"NNWIIM8C","itemType":"journalArticle","title":"Held","DOI":"10.1007/bf03392100"}}`),
		json.RawMessage(`{"key":"PDFNNWII","data":{"key":"PDFNNWII","itemType":"attachment","parentItem":"NNWIIM8C","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"NOPDF222","data":{"key":"NOPDF222","itemType":"journalArticle","title":"Bare","DOI":"10.1/nopdf"}}`),
	}); err != nil {
		t.Fatalf("seed library item: %v", err)
	}
	db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a library duplicate must not be resolved again: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	var manifest bytes.Buffer
	if err := writeImportManifest(&manifest, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Entries: []importManifestEntry{{
			Path: "/tmp/BF03392100.pdf", Classification: "new", Action: "create",
			IdentifierType: "doi", Identifier: "10.1007/BF03392100", Status: "resolved",
			Item: map[string]any{"itemType": "journalArticle", "title": "Held", "DOI": "10.1007/BF03392100"},
		}, {
			// A discovered work has no file, so there is nothing to attach.
			Classification: "new", Action: "create", IdentifierType: "doi", Identifier: "10.1/nopdf", Status: "unresolved",
		}, {
			// An earlier apply handed this file to the recognizer.
			Path: book, Classification: "unidentified", Action: "recognize", Status: "unresolved",
		}, {
			Path: book, Classification: "new", Action: "create", Status: "resolved",
			IdentifierType: "doi", Identifier: "10.1234/book",
			Item: map[string]any{"itemType": "book", "title": "Book", "DOI": "10.1234/book"},
		}, {
			// The bytes are stored alone; the item that owns the DOI has no PDF.
			Path: book, Classification: "new", Action: "create", Status: "resolved",
			IdentifierType: "doi", Identifier: "10.1/nopdf",
			Item: map[string]any{"itemType": "journalArticle", "title": "Bare", "DOI": "10.1/nopdf"},
		}},
	}); err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, manifest.Bytes(), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{manifestPath})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve manifest: %v", err)
	}
	var got importManifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	entry := got.Entries[0]
	if entry.Classification != "duplicate" || entry.Action == "create" || entry.MatchedKey != "NNWIIM8C" || entry.Item != nil {
		t.Fatalf("entry = %+v, want a duplicate of NNWIIM8C that apply does not create", entry)
	}
	if bare := got.Entries[1]; bare.Classification != "duplicate" || bare.Action != "skip" || bare.MatchedKey != "NOPDF222" {
		t.Fatalf("entry without a file = %+v, want a skipped duplicate of NOPDF222", bare)
	}
	if stored := got.Entries[2]; stored.Action != "skip" || stored.MatchedKey != "BKPDF222" {
		t.Fatalf("recognized file = %+v, want it skipped as the stored BKPDF222", stored)
	}
	if stored := got.Entries[3]; stored.Action != "skip" || stored.MatchedKey != "BKPDF222" || stored.Item != nil {
		t.Fatalf("create for stored file = %+v, want a skipped duplicate of BKPDF222", stored)
	}
	if bare := got.Entries[4]; bare.Classification != "attach_candidate" || bare.Action != "attach" || bare.MatchedKey != "NOPDF222" || bare.Item != nil {
		t.Fatalf("file for an item without a PDF = %+v, want it attached to NOPDF222", bare)
	}
}

// One CrossRef 429 aborted a resolve and left its entry unresolved, although a
// re-run succeeded. A throttled read waits out Retry-After and retries.
func TestImportResolveRetriesCrossRefRateLimitHonouringRetryAfter(t *testing.T) {
	var waits []time.Duration
	old := providerRetrySleep
	providerRetrySleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	t.Cleanup(func() { providerRetrySleep = old })
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["Throttled Once"],"DOI":"10.1234/demo"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	item, err := fetchDOIItemWithCache(context.Background(), srv.Client(), "10.1234/demo", nil)
	if err != nil {
		t.Fatalf("fetch after one 429: %v", err)
	}
	if item["title"] != "Throttled Once" {
		t.Fatalf("item = %#v", item)
	}
	if len(waits) != 1 || waits[0] != 3*time.Second {
		t.Fatalf("waits = %v, want one 3s wait from Retry-After", waits)
	}
}

// An entry whose identifier was edited keeps metadata for the old DOI. If the
// new DOI cannot be resolved, apply must not create the old record; if it is
// resolved, the entry's generated title must follow it.
func TestImportResolveManifestRefreshOfEditedDOI(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantStatus string
		wantTitle  string
		wantErr    bool
	}{
		{name: "provider failure leaves the entry unresolved", status: http.StatusInternalServerError, wantStatus: "unresolved", wantTitle: "Old Paper", wantErr: true},
		{name: "success replaces the generated title", status: http.StatusOK, wantStatus: "resolved", wantTitle: "New Paper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != http.StatusOK {
					http.Error(w, "unavailable", tc.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["New Paper"],"DOI":"10.1234/new"}}`))
			}))
			t.Cleanup(srv.Close)
			withBase(t, &enrichCrossRefBase, srv.URL)
			manifestPath := filepath.Join(t.TempDir(), "manifest.json")
			var manifest bytes.Buffer
			if err := writeImportManifest(&manifest, importManifest{
				SchemaVersion: importManifestSchemaVersion,
				Entries: []importManifestEntry{{
					Path: "/tmp/paper.pdf", Classification: "new", Action: "create",
					IdentifierType: "doi", Identifier: "10.1234/new", Status: "resolved", Title: "Old Paper",
					Item: map[string]any{"itemType": "journalArticle", "title": "Old Paper", "DOI": "10.1234/old"},
				}},
			}); err != nil {
				t.Fatalf("encode manifest: %v", err)
			}
			if err := os.WriteFile(manifestPath, manifest.Bytes(), 0o600); err != nil {
				t.Fatalf("write manifest: %v", err)
			}
			cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{manifestPath})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); (err != nil) != tc.wantErr {
				t.Fatalf("import resolve error = %v, want error %v", err, tc.wantErr)
			}
			var got importManifest
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("decode manifest %q: %v", out.String(), err)
			}
			if entry := got.Entries[0]; entry.Status != tc.wantStatus || entry.Title != tc.wantTitle {
				t.Fatalf("entry status/title = %q/%q, want %q/%q", entry.Status, entry.Title, tc.wantStatus, tc.wantTitle)
			}
		})
	}
}

// A corrected identifier pasted as a resolver URL is looked up as the DOI.
func TestImportResolveManifestRefreshSendsTheNormalizedDOI(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["Found"],"DOI":"10.1234/new"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SetContext(context.Background())
	cmd.SetErr(&bytes.Buffer{})
	m, err := refreshImportManifestCreates(cmd, &rootFlags{timeout: 5 * time.Second}, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Entries: []importManifestEntry{{
			Path: "/tmp/paper.pdf", Action: "create", IdentifierType: "doi",
			Identifier: "https://doi.org/10.1234/new", Status: "unresolved",
		}},
	})
	if err != nil || m.Entries[0].Status != "resolved" {
		t.Fatalf("entry = %+v, err = %v; want resolved", m.Entries[0], err)
	}
	if len(paths) != 1 || paths[0] != "/works/10.1234%2Fnew" {
		t.Fatalf("provider paths = %v, want /works/10.1234%%2Fnew", paths)
	}
	if got := importEntrySourceURL(m.Entries[0], m.Entries[0].Item); got != "https://doi.org/10.1234/new" {
		t.Fatalf("attachment source URL = %q, want https://doi.org/10.1234/new", got)
	}
}

// The filing a reviewer set on an entry's item survives a metadata refresh.
func TestImportResolveManifestRefreshKeepsReviewedCollections(t *testing.T) {
	srv := importResolveCrossRefWorkServer(t, "New Paper", "10.1234/new")
	withBase(t, &enrichCrossRefBase, srv.URL)
	cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SetContext(context.Background())
	cmd.SetErr(&bytes.Buffer{})
	m, err := refreshImportManifestCreates(cmd, &rootFlags{timeout: 5 * time.Second}, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Entries: []importManifestEntry{{
			Path: "/tmp/paper.pdf", Action: "create", IdentifierType: "doi", Identifier: "10.1234/new", Status: "resolved",
			Item: map[string]any{"itemType": "journalArticle", "title": "Old", "DOI": "10.1234/old", "collections": []any{"ABCD2345"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := connectorCollectionKeyFromItem(m.Entries[0].Item); got != "ABCD2345" || m.Entries[0].Item["title"] != "New Paper" {
		t.Fatalf("item = %#v, want new metadata filed in ABCD2345", m.Entries[0].Item)
	}
}

// A DOI may contain '#' ("10.1000/456#789", the DOI Handbook's example). A
// pasted resolver URL encodes it as %23; the attachment source must keep it
// encoded, or the resolver sees only "10.1000/456".
func TestImportEntrySourceURLEncodesReservedDOICharacters(t *testing.T) {
	entry := importManifestEntry{IdentifierType: "doi", Identifier: "https://doi.org/10.1000/456%23789"}
	if got := importEntrySourceURL(entry, nil); got != "https://doi.org/10.1000/456%23789" {
		t.Fatalf("source URL = %q, want https://doi.org/10.1000/456%%23789", got)
	}
	if got := itemCreateSourceURI(map[string]any{"DOI": "10.1000/456#789"}); got != "https://doi.org/10.1000/456%23789" {
		t.Fatalf("item source URI = %q, want the # encoded", got)
	}
}

// Two PDFs of one paper propose one item; the second file is named, not
// dropped.
func TestImportResolveDirectoryCreatesOneItemPerDOI(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a 10.1234%2Fdemo.pdf", "b 10.1234%2FDEMO.pdf"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["Demo"]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	iprSeedSyncedLibrary(t)

	cmd := newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{dir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve dir: %v", err)
	}
	var got importManifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(got.Entries) != 2 || got.Entries[0].Action != "create" {
		t.Fatalf("entries = %+v, want the first to create the item", got.Entries)
	}
	if second := got.Entries[1]; second.Action != "skip" || second.Item != nil || !strings.Contains(second.Note, "entry 1") {
		t.Fatalf("second entry = %+v, want a skip naming entry 1", second)
	}

	// Entries that a provider failure left unresolved become creates only in
	// the refresh, which must apply the same rule.
	for i := range got.Entries {
		got.Entries[i].Action, got.Entries[i].Status, got.Entries[i].Item = "create", "unresolved", nil
	}
	manifestPath := writeImportApplyTestManifest(t, got)
	cmd = newImportResolveCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{manifestPath})
	out.Reset()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import resolve manifest: %v", err)
	}
	got = importManifest{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode refreshed manifest: %v", err)
	}
	if got.Entries[0].Action != "create" || got.Entries[1].Action != "skip" {
		t.Fatalf("refreshed entries = %+v, want one create", got.Entries)
	}
}
