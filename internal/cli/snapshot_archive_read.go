// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

type snapshotRecord struct {
	key     string
	version int
	data    map[string]any
}

type snapshotArchive struct {
	source              string
	plane               string
	collectionsCoverage string
	collections         map[string]snapshotRecord
	items               map[string]snapshotRecord
	searches            map[string]snapshotRecord
}

// readSnapshotArchive verifies the entire two-file archive before planning can
// use any of it. The only paths it opens come from the command's file argument.
func readSnapshotArchive(path, assertedSource string) (snapshotArchive, error) {
	var archive snapshotArchive
	if path == "-" || path == "" {
		return archive, fmt.Errorf("import snapshot requires a regular JSONL file; stdin is not supported")
	}
	manifestPath := path + ".manifest.json"
	if err := requireSnapshotFile(manifestPath); err != nil {
		return archive, err
	}
	lf, err := readExportLockfile(manifestPath)
	if err != nil {
		return archive, err
	}
	if lf.SchemaVersion != 2 && lf.SchemaVersion != 3 {
		return archive, fmt.Errorf("unsupported snapshot manifest schema_version %d; use version 2 or 3", lf.SchemaVersion)
	}
	if lf.Format != "jsonl" {
		return archive, fmt.Errorf("snapshot format %q cannot be imported; use export snapshot --format jsonl", lf.Format)
	}
	if err := requireSnapshotFile(path); err != nil {
		return archive, err
	}
	needsSourceFlag := lf.Count == 0
	archive.items, archive.source, err = readSnapshotItems(path, lf, &needsSourceFlag)
	if err != nil {
		return archive, err
	}
	archive.collectionsCoverage = snapshotCoverageUnavailable
	if lf.SchemaVersion == 3 {
		if lf.Source != nil {
			archive.plane = lf.Source.Plane
			if err := agreeSnapshotLibrary(&archive.source, lf.Source.Library); err != nil {
				return archive, fmt.Errorf("manifest source: %w", err)
			}
			needsSourceFlag = needsSourceFlag && lf.Source.Library == ""
		}
		if lf.Resources != nil {
			if section := lf.Resources.Collections; section != nil {
				archive.collectionsCoverage = section.Coverage
				archive.collections, err = readSnapshotSection("collections", section, &archive.source)
				if err != nil {
					return archive, err
				}
			}
			if section := lf.Resources.Searches; section != nil {
				archive.searches, err = readSnapshotSection("searches", section, &archive.source)
				if err != nil {
					return archive, err
				}
			}
		}
	}
	if assertedSource != "" {
		if !snapshotLibraryPattern.MatchString(assertedSource) {
			return archive, fmt.Errorf("--source-library must be users/<id> or groups/<id> with a real numeric ID")
		}
		if archive.source != "" && assertedSource != archive.source {
			return archive, fmt.Errorf("--source-library %s contradicts archive source %s", assertedSource, archive.source)
		}
		archive.source = assertedSource
	}
	if archive.source == "" || assertedSource == "" && needsSourceFlag {
		return archive, fmt.Errorf("the archive does not identify one source library; specify --source-library users/<id> or groups/<id>")
	}
	return archive, nil
}

func requireSnapshotFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("reading snapshot %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("snapshot path %q is not a regular file", path)
	}
	return nil
}

func readSnapshotItems(path string, lf exportLockfile, needsSourceFlag *bool) (map[string]snapshotRecord, string, error) {
	if lf.Count != len(lf.Items) {
		return nil, "", fmt.Errorf("manifest item count %d does not match its %d item entries", lf.Count, len(lf.Items))
	}
	// readExportLockfile sorts entries by key. Using the observed digests to
	// compare against these entries also makes this aggregate check independent
	// of line order and avoids keeping a second copy of the item stream.
	entries := make(map[string]exportLockItem, lf.Count)
	aggregate := sha256.New()
	for _, entry := range lf.Items {
		if _, dup := entries[entry.Key]; dup {
			return nil, "", fmt.Errorf("duplicate item key %q in snapshot manifest", entry.Key)
		}
		entries[entry.Key] = entry
		_, _ = fmt.Fprintf(aggregate, "%s:%s\n", entry.Key, entry.ContentSHA256)
	}
	if hex.EncodeToString(aggregate.Sum(nil)) != lf.ContentSHA256 {
		return nil, "", fmt.Errorf("snapshot manifest item aggregate digest does not match")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("opening snapshot: %w", err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	items := make(map[string]snapshotRecord, lf.Count)
	var source string
	for lineNo := 1; ; lineNo++ {
		line, readErr := r.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, "", fmt.Errorf("reading snapshot line %d: %w", lineNo, readErr)
		}
		if len(line) == 0 {
			break // EOF with no final record
		}
		item, library, err := decodeSnapshotRecord("items", line, true)
		if err != nil {
			return nil, "", fmt.Errorf("snapshot line %d: %w", lineNo, err)
		}
		if _, dup := items[item.key]; dup {
			return nil, "", fmt.Errorf("snapshot line %d: duplicate item key %s", lineNo, item.key)
		}
		entry, present := entries[item.key]
		if !present || item.version != entry.Version {
			return nil, "", fmt.Errorf("snapshot line %d: item %s key or version does not match the manifest", lineNo, item.key)
		}
		digest, err := exportItemContentSHA256(line)
		if err != nil || digest != entry.ContentSHA256 {
			return nil, "", fmt.Errorf("snapshot line %d: item %s content digest does not match the manifest", lineNo, item.key)
		}
		items[item.key] = item
		*needsSourceFlag = *needsSourceFlag || library == ""
		if err := agreeSnapshotLibrary(&source, library); err != nil {
			return nil, "", fmt.Errorf("snapshot line %d, item %s: %w", lineNo, item.key, err)
		}
	}
	if len(items) != lf.Count {
		return nil, "", fmt.Errorf("snapshot has %d item lines; manifest records %d", len(items), lf.Count)
	}
	return items, source, nil
}

func readSnapshotSection(resource string, section *snapshotResourceSection, source *string) (map[string]snapshotRecord, error) {
	if section.Count != len(section.Objects) {
		return nil, fmt.Errorf("snapshot %s count %d does not match its %d objects", resource, section.Count, len(section.Objects))
	}
	if section.Coverage != snapshotCoverageComplete && section.SHA256 == "" {
		return nil, nil // Coverage states without captured data may omit the digest.
	}
	objects := make(map[string]snapshotRecord, section.Count)
	digests := make([]string, 0, section.Count)
	for i, raw := range section.Objects {
		record, library, err := decodeSnapshotRecord(resource, raw, true)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s object %d: %w", resource, i+1, err)
		}
		if err := agreeSnapshotLibrary(source, library); err != nil {
			return nil, fmt.Errorf("snapshot %s %s: %w", resource, record.key, err)
		}
		if _, dup := objects[record.key]; dup {
			return nil, fmt.Errorf("duplicate %s key %s in snapshot manifest", resource, record.key)
		}
		digest, err := exportItemContentSHA256(raw)
		if err != nil {
			return nil, fmt.Errorf("hashing snapshot %s %s: %w", resource, record.key, err)
		}
		digests = append(digests, record.key+":"+digest+"\n")
		objects[record.key] = record
	}
	slices.Sort(digests)
	hash := sha256.New()
	for _, entry := range digests {
		_, _ = io.WriteString(hash, entry)
	}
	if hex.EncodeToString(hash.Sum(nil)) != section.SHA256 {
		return nil, fmt.Errorf("snapshot %s section digest does not match", resource)
	}
	return objects, nil
}

// decodeSnapshotRecord also checks target rows. A record with a bad key or
// inconsistent data cannot prove absence or provide a usable write guard.
func decodeSnapshotRecord(resource string, raw []byte, archived bool) (snapshotRecord, string, error) {
	var wire struct {
		Key     string          `json:"key"`
		Version json.RawMessage `json:"version"`
		Data    map[string]any  `json:"data"`
		Library json.RawMessage `json:"library"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return snapshotRecord{}, "", fmt.Errorf("invalid %s envelope: %w", resource, err)
	}
	if !validSnapshotKey(wire.Key) || wire.Data == nil {
		return snapshotRecord{}, "", fmt.Errorf("invalid %s envelope for key %q: expected a Zotero key and data object", resource, wire.Key)
	}
	versionText := string(wire.Version)
	version, versionErr := strconv.Atoi(versionText)
	missingVersion := archived && (versionText == "" || versionText == `""`)
	if !missingVersion && (versionErr != nil || version < 0 || !archived && version == 0) {
		return snapshotRecord{}, "", fmt.Errorf("%s %s has an invalid envelope version", resource, wire.Key)
	}
	// Zotero unwraps another data object before checking the write guard.
	// Never let archive fields replace the key or version that we send.
	if _, nested := wire.Data["data"]; nested {
		return snapshotRecord{}, "", fmt.Errorf("%s %s has a reserved nested data member", resource, wire.Key)
	}
	if key, exists := wire.Data["key"]; exists && key != wire.Key {
		return snapshotRecord{}, "", fmt.Errorf("%s %s data.key does not match the envelope", resource, wire.Key)
	}
	if rawVersion, exists := wire.Data["version"]; exists && (!archived || rawVersion != "") {
		number, numeric := rawVersion.(float64)
		dataVersion := int(number)
		if !numeric || dataVersion < 0 || float64(dataVersion) != number || !missingVersion && dataVersion != version {
			return snapshotRecord{}, "", fmt.Errorf("%s %s data.version does not match the envelope", resource, wire.Key)
		}
		if missingVersion {
			version = dataVersion
		}
	}
	if resource == "items" && stringFromMap(wire.Data, "itemType") == "" {
		return snapshotRecord{}, "", fmt.Errorf("item %s has no data.itemType", wire.Key)
	}
	return snapshotRecord{wire.Key, version, wire.Data}, snapshotEnvelopeLibrary(wire.Library), nil
}

func validSnapshotKey(key string) bool {
	return len(key) == zoteroKeyLength && strings.Trim(key, zoteroKeyAlphabet) == ""
}

func snapshotEnvelopeLibrary(raw json.RawMessage) string {
	var library struct {
		Type string `json:"type"`
		ID   uint64 `json:"id"`
	}
	if json.Unmarshal(raw, &library) == nil && library.ID != 0 && (library.Type == "user" || library.Type == "group") {
		return fmt.Sprintf("%ss/%d", library.Type, library.ID)
	}
	return ""
}

// Missing metadata cannot override a concrete identity. All concrete
// identities must agree, including the manifest and each auxiliary resource.
func agreeSnapshotLibrary(known *string, observed string) error {
	if observed == "" {
		return nil
	}
	if *known != "" && *known != observed {
		return fmt.Errorf("conflicting source libraries %s and %s", *known, observed)
	}
	*known = observed
	return nil
}
