// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/mutation"
)

const testWriteMarker = "zotio-write-0123456789abcdef0123456789abcdef"

const markerLibraryPrefix = "/users/4321"

// markerLibrary is a Web library whose attachments carry every URL shape the
// repair must tell apart, one of them in the trash; it records each PATCH it
// receives.
type markerLibrary struct {
	mu      sync.Mutex
	urls    map[string]string
	trashed map[string]bool
	patches map[string]map[string]any
	guards  map[string]string
}

func newMarkerLibrary() *markerLibrary {
	return &markerLibrary{
		urls: map[string]string{
			"ATTA2345": "https://example.org/a.pdf#" + testWriteMarker,
			"ATTB2345": "https://example.org/b.pdf#page=2&" + testWriteMarker,
			"ATTC2345": "https://example.org/c.pdf#page=3",
			"ATTD2345": "https://example.org/d.pdf#zotio-write-notamarker",
			"ATTE2345": "file:///tmp/e.pdf#" + testWriteMarker,
			"ATTF2345": "",
			"ATTG2345": "https://example.org/g.pdf#" + testWriteMarker,
		},
		trashed: map[string]bool{"ATTG2345": true},
		patches: map[string]map[string]any{},
		guards:  map[string]string{},
	}
}

func (l *markerLibrary) item(key string) map[string]any {
	data := map[string]any{"key": key, "version": 7, "itemType": "attachment", "linkMode": "imported_url", "url": l.urls[key]}
	if l.trashed[key] {
		data["deleted"] = 1
	}
	return map[string]any{"key": key, "version": 7, "data": data}
}

func (l *markerLibrary) hasKey(key string) bool {
	_, ok := l.urls[key]
	return ok
}

func (l *markerLibrary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	key := strings.TrimPrefix(r.URL.Path, markerLibraryPrefix+"/items/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == markerLibraryPrefix+"/items":
		if r.URL.Query().Get("itemType") != "attachment" {
			http.Error(w, "unexpected item filter", http.StatusBadRequest)
			return
		}
		// Like Zotero, the list leaves trashed items out unless asked.
		withTrash := r.URL.Query().Get("includeTrashed") == "1"
		keys := make([]string, 0, len(l.urls))
		for k := range l.urls {
			if withTrash || !l.trashed[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		rows := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			rows = append(rows, l.item(k))
		}
		_ = json.NewEncoder(w).Encode(rows)
	case r.Method == http.MethodGet && l.hasKey(key):
		w.Header().Set("Last-Modified-Version", "7")
		_ = json.NewEncoder(w).Encode(l.item(key))
	case r.Method == http.MethodPatch:
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		l.patches[key] = body
		l.guards[key] = r.Header.Get("If-Unmodified-Since-Version")
		if u, ok := body["url"].(string); ok {
			l.urls[key] = u
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// runStripWriteMarkers runs the command under hybrid routing: reads default
// to a Zotero desktop that has not synced the marked attachments yet, while
// writes go to the Web library. Any desktop request fails the test, because
// the scan must read the plane the PATCH lands on.
func runStripWriteMarkers(t *testing.T, lib *markerLibrary, yes bool) mutation.Envelope {
	t.Helper()
	web := httptest.NewServer(lib)
	t.Cleanup(web.Close)
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = web.URL
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })
	saved := http.DefaultTransport
	http.DefaultTransport = authConfigRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Port() == "23119" {
			t.Errorf("request reached the unsynced desktop: %s %s", r.Method, r.URL)
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader("[]")), Request: r,
			}, nil
		}
		return saved.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = saved })
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_API_KEY", "fixture-key")
	t.Setenv("ZOTERO_USER_ID", strings.TrimPrefix(markerLibraryPrefix, "/users/"))
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{asJSON: true, yes: yes, timeout: 5 * time.Second, maxChanges: -1}
	cmd := newAttachmentsStripWriteMarkersCmd(flags)
	cmd.SetArgs(nil)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("attachments strip-write-markers: %v\n%s", err, out.String())
	}
	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope %q: %v", out.String(), err)
	}
	return env
}

// The preview names exactly the attachments that carry a real zotio marker,
// the trashed one included: a foreign fragment, a look-alike part and an
// empty URL are not touched.
func TestStripWriteMarkersPreviewListsOnlyMarkedAttachments(t *testing.T) {
	lib := newMarkerLibrary()
	env := runStripWriteMarkers(t, lib, false)
	if env.Mode != "preview" || len(lib.patches) != 0 {
		t.Fatalf("mode=%q patches=%v, want a preview that sends nothing", env.Mode, lib.patches)
	}
	want := map[string]string{
		"ATTA2345": "https://example.org/a.pdf",
		"ATTB2345": "https://example.org/b.pdf#page=2",
		"ATTE2345": "file:///tmp/e.pdf",
		"ATTG2345": "https://example.org/g.pdf",
	}
	got := map[string]string{}
	for _, op := range env.Plan.Operations {
		if len(op.Changes) != 1 || op.Changes[0].Field != "url" {
			t.Fatalf("op %s changes = %+v, want one url change", op.Key, op.Changes)
		}
		got[op.Key], _ = op.Changes[0].Add.(string)
	}
	if len(got) != len(want) {
		t.Fatalf("planned keys = %v, want exactly %v", got, want)
	}
	for key, cleaned := range want {
		if got[key] != cleaned {
			t.Errorf("planned url for %s = %q, want %q", key, got[key], cleaned)
		}
	}
}

// Apply sends one guarded PATCH per marked attachment, the trashed one
// included, and the journal holds the old URL so journal undo can restore it.
func TestStripWriteMarkersApplyPatchesGuardedAndRecordsUndo(t *testing.T) {
	lib := newMarkerLibrary()
	env := runStripWriteMarkers(t, lib, true)
	if env.Result == nil || env.Result.Summary.Applied != 4 {
		t.Fatalf("result = %+v, want four applied repairs", env.Result)
	}
	if len(lib.patches) != 4 {
		t.Fatalf("patches = %v, want four", lib.patches)
	}
	for key, body := range lib.patches {
		if len(body) != 1 || strings.Contains(body["url"].(string), "zotio-write-") {
			t.Errorf("PATCH %s body = %v, want only a url without the marker", key, body)
		}
		if lib.guards[key] != "7" {
			t.Errorf("PATCH %s If-Unmodified-Since-Version = %q, want 7", key, lib.guards[key])
		}
	}
	if lib.urls["ATTB2345"] != "https://example.org/b.pdf#page=2" || lib.urls["ATTC2345"] != "https://example.org/c.pdf#page=3" {
		t.Fatalf("urls after repair = %v, want other fragments kept", lib.urls)
	}
	journal, _ := env.Journal.(map[string]any)
	runID, _ := journal["run_id"].(string)
	entry, _, err := readJournalEntryForUndo(runID)
	if err != nil {
		t.Fatalf("journal entry for %q: %v", runID, err)
	}
	inverse, refused := mutation.InverseOps(entry)
	if len(refused) != 0 || len(inverse) != 4 {
		t.Fatalf("inverse=%+v refused=%+v, want four url restores", inverse, refused)
	}
	for _, op := range inverse {
		if op.Key == "ATTA2345" && (op.Changes[0].Add != "https://example.org/a.pdf#"+testWriteMarker || op.Changes[0].Remove != "https://example.org/a.pdf") {
			t.Fatalf("undo of ATTA2345 = %+v, want the marked URL restored", op.Changes)
		}
	}
}
