// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// snapshotServer serves five records in pages. Per request it consults pageFn,
// which may replace the body or report a library version.
type snapshotServer struct {
	mu      sync.Mutex
	version string
	total   string
	body    func(start, limit int) (any, bool)
	starts  []int
}

func newSnapshotServer(t *testing.T, s *snapshotServer) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/0/collections", "/users/0/searches":
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.version != "" {
				w.Header().Set("Last-Modified-Version", s.version)
			}
			_, _ = w.Write([]byte(`[]`))
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		s.mu.Lock()
		s.starts = append(s.starts, start)
		version := s.version
		if s.total != "" {
			w.Header().Set("Total-Results", s.total)
		}
		override, replaced := (any)(nil), false
		if s.body != nil {
			override, replaced = s.body(start, limit)
		}
		s.mu.Unlock()
		if version != "" {
			w.Header().Set("Last-Modified-Version", version)
		}
		if replaced {
			_ = json.NewEncoder(w).Encode(override)
			return
		}
		page := []map[string]any{}
		for i := start; i < start+limit && i < 5; i++ {
			page = append(page, snapshotFormatItem(i))
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
}

func publishedSnapshot(t *testing.T, output string) (data, manifest []byte) {
	t.Helper()
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err = os.ReadFile(output + ".manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	return data, manifest
}

func assertSnapshotUnchanged(t *testing.T, output string, wantData, wantManifest []byte) {
	t.Helper()
	gotData, gotManifest := publishedSnapshot(t, output)
	if string(gotData) != string(wantData) || string(gotManifest) != string(wantManifest) {
		t.Fatalf("a failed export replaced the previous snapshot or manifest")
	}
}

func exitCodeOf(err error) int {
	var coded *cliError
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

// A 200 null page is a malformed answer, not the end of the library. Treating
// it as EOF published an empty or truncated snapshot over the previous backup.
func TestExportSnapshotRefusesNullPageAndKeepsPreviousSnapshot(t *testing.T) {
	for _, format := range []string{"jsonl", "bibtex"} {
		for _, nullAt := range []int{0, 2} {
			t.Run(format+"-null-at-"+strconv.Itoa(nullAt), func(t *testing.T) {
				srv := &snapshotServer{version: "7"}
				newSnapshotServer(t, srv)
				output := filepath.Join(t.TempDir(), "library.out")
				if err := runSnapshotFormat(output, format, false); err != nil {
					t.Fatalf("seed snapshot: %v", err)
				}
				wantData, wantManifest := publishedSnapshot(t, output)

				srv.mu.Lock()
				srv.body = func(start, limit int) (any, bool) { return nil, start == nullAt }
				srv.mu.Unlock()
				err := runSnapshotFormat(output, format, false)
				if err == nil {
					t.Fatal("a null page was accepted as success")
				}
				assertSnapshotUnchanged(t, output, wantData, wantManifest)
				if cp, ok := readExportCheckpoint(output + ".checkpoint.json"); ok && cp.Done {
					t.Fatalf("null page marked the checkpoint done: %+v", cp)
				}
			})
		}
	}
}

func TestExportSnapshotAcceptsEmptyArrayAsEmptyLibrary(t *testing.T) {
	srv := &snapshotServer{version: "7", body: func(int, int) (any, bool) { return []any{}, true }}
	newSnapshotServer(t, srv)
	output := filepath.Join(t.TempDir(), "library.jsonl")
	if err := runSnapshotFormat(output, "jsonl", false); err != nil {
		t.Fatalf("empty library: %v", err)
	}
	assertSnapshotFormatManifest(t, output, "jsonl", 0)
}

// An edit between pages shifts the offsets: the listing repeats one record and
// drops another. The export must stop instead of certifying that traversal.
func TestExportSnapshotRefusesLibraryChangeBetweenPages(t *testing.T) {
	srv := &snapshotServer{version: "7"}
	newSnapshotServer(t, srv)
	output := filepath.Join(t.TempDir(), "library.jsonl")
	if err := runSnapshotFormat(output, "jsonl", false); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	wantData, wantManifest := publishedSnapshot(t, output)

	srv.mu.Lock()
	srv.body = func(start, limit int) (any, bool) {
		if start == 0 {
			return nil, false
		}
		srv.version = "8" // the edit lands after the first page
		return nil, false
	}
	srv.mu.Unlock()
	err := runSnapshotFormat(output, "jsonl", false)
	if err == nil {
		t.Fatal("export succeeded across a library change")
	}
	if exitCodeOf(err) != 9 {
		t.Fatalf("exit code = %d (%v), want 9", exitCodeOf(err), err)
	}
	assertSnapshotUnchanged(t, output, wantData, wantManifest)
}

// A resumed run replays a saved offset, so it must start on the same library
// version the checkpoint recorded.
func TestExportSnapshotResumeRefusesChangedLibraryVersion(t *testing.T) {
	srv := &snapshotServer{version: "7"}
	newSnapshotServer(t, srv)
	output := filepath.Join(t.TempDir(), "library.jsonl")
	if err := runSnapshotFormat(output, "jsonl", false); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	wantData, wantManifest := publishedSnapshot(t, output)

	failSecond := true
	srv.mu.Lock()
	srv.body = func(start, limit int) (any, bool) {
		if start == 2 && failSecond {
			return nil, true // JSON null interrupts the run after one page
		}
		return nil, false
	}
	srv.mu.Unlock()
	if err := runSnapshotFormat(output, "jsonl", false); err == nil {
		t.Fatal("interrupted export succeeded")
	}
	checkpointPath := output + ".checkpoint.json"
	cp, ok := readExportCheckpoint(checkpointPath)
	if !ok || cp.NextStart != 2 || cp.LibraryVersion != "7" {
		t.Fatalf("checkpoint = %+v, readable=%v; want offset 2 at library version 7", cp, ok)
	}

	srv.mu.Lock()
	srv.version = "8"
	failSecond = false
	srv.starts = nil
	srv.mu.Unlock()
	err := runSnapshotFormat(output, "jsonl", true)
	if err == nil || exitCodeOf(err) != 9 {
		t.Fatalf("resume across a library change = %v, want exit 9", err)
	}
	assertSnapshotUnchanged(t, output, wantData, wantManifest)

	srv.mu.Lock()
	srv.version = "7"
	srv.mu.Unlock()
	if err := runSnapshotFormat(output, "jsonl", true); err != nil {
		t.Fatalf("resume on the recorded version: %v", err)
	}
	assertSnapshotFormatManifest(t, output, "jsonl", 5)
}

func TestExportSnapshotRefusesChangedTotalWithoutVersion(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run("resume="+strconv.FormatBool(resume), func(t *testing.T) {
			srv := &snapshotServer{total: "5"}
			newSnapshotServer(t, srv)
			output := filepath.Join(t.TempDir(), "library.jsonl")
			if err := runSnapshotFormat(output, "jsonl", false); err != nil {
				t.Fatal(err)
			}
			data, manifest := publishedSnapshot(t, output)

			// Delete the first row after page one. Offset two now skips item
			// two, but no key repeats to expose the loss in the manifest.
			interrupt := resume
			srv.mu.Lock()
			srv.body = func(start, limit int) (any, bool) {
				switch start {
				case 0:
					srv.total = "4"
					return nil, false
				case 2:
					if interrupt {
						return nil, true // JSON null leaves the first page checkpointed
					}
					return []any{snapshotFormatItem(3), snapshotFormatItem(4)}, true
				default:
					return []any{}, true
				}
			}
			srv.mu.Unlock()
			if resume {
				if err := runSnapshotFormat(output, "jsonl", false); err == nil {
					t.Fatal("interrupted export succeeded")
				}
				srv.mu.Lock()
				interrupt = false
				srv.mu.Unlock()
			}
			err := runSnapshotFormat(output, "jsonl", resume)
			if err == nil || exitCodeOf(err) != 9 {
				t.Fatalf("export after Total-Results changed = %v, want exit 9", err)
			}
			assertSnapshotUnchanged(t, output, data, manifest)
		})
	}
}

func TestBuildExportLockfileRejectsDuplicateKeys(t *testing.T) {
	a, _ := json.Marshal(snapshotFormatItem(1))
	b, _ := json.Marshal(snapshotFormatItem(2))
	if _, err := buildExportLockfile("library", "jsonl", []json.RawMessage{a, b, a}); err == nil {
		t.Fatal("duplicate key accepted by the manifest builder")
	}
	if _, err := buildExportLockfile("library", "jsonl", []json.RawMessage{a, b}); err != nil {
		t.Fatalf("distinct keys rejected: %v", err)
	}
}

// --limit caps the snapshot, so the manifest must say its items may be a
// prefix of the scope; verify reads that to avoid reporting the rest as added.
func TestExportSnapshotManifestRecordsLimitTruncation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit string
		want  bool
	}{
		{"cap reached", "2", true},
		{"cap above library size", "10", false},
		{"no cap", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newSnapshotServer(t, &snapshotServer{})
			output := filepath.Join(t.TempDir(), "snap.jsonl")
			cmd := newExportSnapshotCmd(&rootFlags{asJSON: true})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"--output", output, "--limit", tc.limit})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("export snapshot --limit %s: %v", tc.limit, err)
			}
			_, manifest := publishedSnapshot(t, output)
			var lf exportLockfile
			if err := json.Unmarshal(manifest, &lf); err != nil {
				t.Fatalf("decode manifest: %v", err)
			}
			if lf.Truncated != tc.want {
				t.Fatalf("manifest truncated = %v with %d items, want %v", lf.Truncated, lf.Count, tc.want)
			}
		})
	}
}

// Verify must not report "no drift" for a file that is not a manifest, or for
// a manifest whose item list no longer matches its count and digest.
func TestExportSnapshotVerifyRefusesNonManifestAndCutItemList(t *testing.T) {
	// Serves each recorded key, so an accepted manifest verifies clean.
	exportVerifyTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var i int
		if _, err := fmt.Sscanf(path.Base(r.URL.Path), "K%03d", &i); err != nil {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_ = json.NewEncoder(w).Encode(snapshotFormatItem(i))
	})
	item := func(i int) json.RawMessage {
		raw, err := json.Marshal(snapshotFormatItem(i))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	lf, err := buildExportLockfile("library", "jsonl", []json.RawMessage{item(0), item(1)})
	if err != nil {
		t.Fatal(err)
	}
	lf.SchemaVersion, lf.Truncated = 2, true
	cut := lf
	cut.Items = lf.Items[:1]
	recounted := cut
	recounted.Count = 1
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"empty object":             {`{}`, "schema_version"},
		"entry removed":            {encode(cut), "count 2"},
		"entry removed, recounted": {encode(recounted), "digest"},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeSnapshotManifestFixture(t, tc.body)
			verify := newExportSnapshotVerifyCmd(&rootFlags{asJSON: true})
			verify.SilenceErrors, verify.SilenceUsage = true, true
			verify.SetArgs([]string{path, "--fail-on-drift"})
			verify.SetOut(io.Discard)
			err := verify.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("verify error = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// The preview must report the refusal the real run would make, not promise to
// replace a path that cannot be published over.
func TestExportSnapshotDryRunRefusesUnpublishablePaths(t *testing.T) {
	for _, suffix := range []string{"", ".manifest.json", ".partial", ".manifest.json.partial", ".checkpoint.json.items.jsonl"} {
		t.Run("output"+suffix, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "library.bib")
			if err := os.Mkdir(output+suffix, 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := newExportSnapshotCmd(&rootFlags{asJSON: true, dryRun: true})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"--output", output, "--format", "bibtex"})
			cmd.SetOut(io.Discard)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "refusing") {
				t.Fatalf("dry-run error = %v, want the publication refusal", err)
			}
		})
	}
}
