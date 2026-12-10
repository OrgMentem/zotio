// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const snapshotTestDate = "2024-02-03T04:05:06Z"

func snapshotTestKey(i int) string {
	key := []byte("ZZZZZZZZ")
	for j := len(key) - 1; i > 0; j-- {
		key[j] = zoteroKeyAlphabet[i%len(zoteroKeyAlphabet)]
		i /= len(zoteroKeyAlphabet)
	}
	return string(key)
}

func snapshotTestData(key, itemType, title string) map[string]any {
	return map[string]any{"key": key, "version": 4, "itemType": itemType, "title": title, "dateAdded": snapshotTestDate, "dateModified": snapshotTestDate}
}

func snapshotTestWire(identity string, data map[string]any) map[string]any {
	row := map[string]any{"key": data["key"], "data": data}
	if version, present := data["version"]; present {
		row["version"] = version
	}
	if identity != "" {
		kind, id, _ := strings.Cut(identity, "/")
		number, _ := strconv.Atoi(id)
		row["library"] = map[string]any{"type": strings.TrimSuffix(kind, "s"), "id": number}
	}
	return row
}

func snapshotMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func snapshotTestArchive(t *testing.T, schema int, identity string, items, collections, searches []map[string]any) (string, exportLockfile) {
	t.Helper()
	fixture := func(rows []map[string]any) ([]json.RawMessage, []exportLockItem, string) {
		objects := make([]json.RawMessage, 0, len(rows))
		lock := make([]exportLockItem, 0, len(rows))
		for _, row := range rows {
			raw := snapshotMarshal(t, snapshotTestWire(identity, row))
			digest, err := exportItemContentSHA256(raw)
			if err != nil {
				t.Fatal(err)
			}
			version, _ := intFromJSONValue(row["version"])
			objects = append(objects, raw)
			lock = append(lock, exportLockItem{Key: row["key"].(string), Version: version, ContentSHA256: digest})
		}
		slices.SortFunc(lock, func(a, b exportLockItem) int { return strings.Compare(a.Key, b.Key) })
		hash := sha256.New()
		for _, item := range lock {
			_, _ = fmt.Fprintf(hash, "%s:%s\n", item.Key, item.ContentSHA256)
		}
		return objects, lock, hex.EncodeToString(hash.Sum(nil))
	}
	rows, lock, digest := fixture(items)
	lf := exportLockfile{SchemaVersion: schema, Scope: "library", Format: "jsonl", Count: len(rows), Items: lock, ContentSHA256: digest}
	if schema == 3 {
		section := func(data []map[string]any) *snapshotResourceSection {
			objects, _, digest := fixture(data)
			return &snapshotResourceSection{Coverage: snapshotCoverageComplete, Objects: objects, Count: len(objects), SHA256: digest}
		}
		lf.Source = &snapshotSource{Plane: snapshotPlaneWeb, Library: identity}
		lf.Resources = &snapshotResources{Collections: section(collections), Searches: section(searches)}
	}
	var buf bytes.Buffer
	for _, row := range rows {
		buf.Write(row)
		buf.WriteByte('\n')
	}
	path := filepath.Join(t.TempDir(), "library.jsonl")
	snapshotTestWrite(t, path, buf.Bytes())
	snapshotTestWrite(t, path+".manifest.json", snapshotMarshal(t, lf))
	return path, lf
}

func snapshotTestWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestImportSnapshotRejectsCorruptArchiveBeforeHTTP(t *testing.T) {
	fake := newSnapshotTestServer(t)
	for _, name := range []string{"edited line", "removed line", "duplicate key", "section count", "section digest", "item aggregate", "translator", "unknown schema"} {
		t.Run(name, func(t *testing.T) {
			items := []map[string]any{snapshotTestData("AAAABBBB", "book", "original title"), snapshotTestData("BBBBCCCC", "book", "second title")}
			path, lf := snapshotTestArchive(t, 3, "users/61", items, nil, nil)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var diagnostic string
			switch name {
			case "edited line":
				data = bytes.ReplaceAll(data, []byte("original title"), []byte("edited title"))
				diagnostic = "content digest"
			case "removed line":
				data = data[bytes.IndexByte(data, '\n')+1:]
				diagnostic = "item lines"
			case "duplicate key":
				line := data[:bytes.IndexByte(data, '\n')+1]
				data = append(bytes.Clone(line), line...)
				diagnostic = "duplicate item key"
			case "section count":
				lf.Resources.Searches.Count++
				diagnostic = "count"
			case "section digest":
				lf.Resources.Searches.SHA256 = strings.Repeat("0", 64)
				diagnostic = "section digest"
			case "item aggregate":
				lf.ContentSHA256 = strings.Repeat("0", 64)
				diagnostic = "aggregate digest"
			case "translator":
				lf.Format = "bibtex"
				diagnostic = "--format jsonl"
			case "unknown schema":
				lf.SchemaVersion = 99
				diagnostic = "schema_version"
			}
			snapshotTestWrite(t, path, data)
			snapshotTestWrite(t, path+".manifest.json", snapshotMarshal(t, lf))
			_, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), diagnostic) || len(fake.requests()) != 0 {
				t.Fatalf("error = %v, requests = %v", err, fake.requests())
			}
		})
	}
}

func TestImportSnapshotVersion2SourceIdentity(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := []map[string]any{snapshotTestData("AAAABBBB", "book", "legacy item")}
	path, _ := snapshotTestArchive(t, 2, "", items, nil, nil)
	_, err := runSnapshotTestCLI(t, "import", "snapshot", path)
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--source-library") || len(fake.requests()) != 0 {
		t.Fatalf("missing source error = %v, requests = %v", err, fake.requests())
	}
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--source-library", "users/61")
	if err != nil || out.Snapshot.Source != "users/61" || out.Snapshot.Mode != "restore" || !strings.Contains(strings.Join(out.Snapshot.Warnings, "\n"), "no usable collections") {
		t.Fatalf("explicit source: %+v, %v", out.Snapshot, err)
	}
	path, _ = snapshotTestArchive(t, 2, "users/71", items, nil, nil)
	out, err = runSnapshotTestCLI(t, "import", "snapshot", path)
	if err != nil || out.Snapshot.Source != "users/71" || out.Snapshot.Mode != "copy" {
		t.Fatalf("derived source: %+v, %v", out.Snapshot, err)
	}
	fake.clearLog()
	_, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--source-library", "users/61")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "contradicts") || len(fake.requests()) != 0 {
		t.Fatalf("contradictory source error = %v, requests = %v", err, fake.requests())
	}
}

func TestImportSnapshotRejectsNestedDataBeforeHTTP(t *testing.T) {
	fake := newSnapshotTestServer(t)
	for _, resource := range []string{"items", "collections", "searches"} {
		t.Run(resource, func(t *testing.T) {
			row := map[string]any{
				"key": "AAAA2222", "version": 4,
				"data": map[string]any{"key": "BBBB2222", "version": 0},
			}
			var items, collections, searches []map[string]any
			switch resource {
			case "items":
				row["itemType"] = "book"
				items = append(items, row)
			case "collections":
				row["name"] = "Collection"
				collections = append(collections, row)
			case "searches":
				row["name"] = "Search"
				searches = append(searches, row)
			}
			path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, collections, searches)
			_, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), resource+" AAAA2222 has a reserved nested data member") || len(fake.requests()) != 0 {
				t.Fatalf("nested data was not refused before HTTP: error=%v requests=%v", err, fake.requests())
			}
		})
	}
}

func TestImportSnapshotAcceptsUnsyncedArchiveVersionsOnly(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := snapshotTestBooks(4)
	delete(items[0], "version")
	items[1]["version"], items[2]["version"] = "", 0
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, nil, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if err != nil || out.Result == nil || out.Result.Summary.Applied != 4 {
		t.Fatalf("archive versions should not guard the create: result=%+v error=%v", out.Result, err)
	}
	for _, post := range fake.posts() {
		for _, body := range post.body {
			if body["version"] != float64(0) {
				t.Errorf("create sent a source version: %v", body)
			}
		}
	}
	fake.clearLog()
	fake.seed(snapshotTestLibrary, "items", items[2])
	_, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if ExitCode(err) != 5 || !strings.Contains(err.Error(), "invalid envelope version") || len(fake.posts()) != 0 {
		t.Fatalf("target version 0 was accepted as a write guard: error=%v posts=%v", err, fake.posts())
	}
}

func TestImportSnapshotRejectsMixedArchiveLibraries(t *testing.T) {
	fake := newSnapshotTestServer(t)
	for _, fault := range []string{"manifest", "items", "collections", "searches"} {
		t.Run(fault, func(t *testing.T) {
			items := snapshotTestBooks(2)
			collection := map[string]any{"key": "CLLN2222", "name": "Collection", "version": 4}
			search := map[string]any{"key": "SEAR2222", "name": "Search", "version": 4}
			path, lf := snapshotTestArchive(t, 3, snapshotTestLibrary, items, []map[string]any{collection}, []map[string]any{search})
			switch fault {
			case "manifest":
				lf.Source.Library = "users/62"
			case "items":
				var lines bytes.Buffer
				lines.Write(snapshotMarshal(t, snapshotTestWire(snapshotTestLibrary, items[0])))
				lines.WriteByte('\n')
				lines.Write(snapshotMarshal(t, snapshotTestWire("users/62", items[1])))
				lines.WriteByte('\n')
				snapshotTestWrite(t, path, lines.Bytes())
			case "collections":
				lf.Resources.Collections.Objects[0] = snapshotMarshal(t, snapshotTestWire("users/62", collection))
			case "searches":
				lf.Resources.Searches.Objects[0] = snapshotMarshal(t, snapshotTestWire("users/62", search))
			}
			snapshotTestWrite(t, path+".manifest.json", snapshotMarshal(t, lf))
			_, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--source-library", snapshotTestLibrary, "--yes")
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), "conflicting source libraries") || !strings.Contains(err.Error(), "users/62") || len(fake.requests()) != 0 {
				t.Fatalf("mixed identities were not refused before HTTP: error=%v requests=%v", err, fake.requests())
			}
		})
	}
}

func TestImportSnapshotSourceFlagMustMatchPartialEvidence(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := snapshotTestBooks(2)
	path, _ := snapshotTestArchive(t, 2, snapshotTestLibrary, items, nil, nil)
	var lines bytes.Buffer
	lines.Write(snapshotMarshal(t, snapshotTestWire(snapshotTestLibrary, items[0])))
	lines.WriteByte('\n')
	lines.Write(snapshotMarshal(t, snapshotTestWire("", items[1])))
	lines.WriteByte('\n')
	snapshotTestWrite(t, path, lines.Bytes())
	for _, source := range [][]string{nil, {"--source-library", "users/62"}} {
		_, err := runSnapshotTestCLI(t, append([]string{"import", "snapshot", path}, source...)...)
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--source-library") || len(fake.requests()) != 0 {
			t.Fatalf("partial source evidence was overridden: error=%v requests=%v", err, fake.requests())
		}
	}
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--source-library", snapshotTestLibrary)
	if err != nil || out.Snapshot.Source != snapshotTestLibrary || out.Plan.Summary.Planned != 2 {
		t.Fatalf("matching source flag did not resolve the archive: snapshot=%+v error=%v", out.Snapshot, err)
	}
}
