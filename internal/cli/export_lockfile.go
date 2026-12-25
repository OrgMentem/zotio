// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// capture canonical item content for reproducible exports.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

const exportLockfileSchemaVersion = 3

type exportLockItem struct {
	Key           string `json:"key"`
	Version       int    `json:"version"`
	Title         string `json:"title,omitempty"`
	ContentSHA256 string `json:"content_sha256"`
}

type exportLockfile struct {
	SchemaVersion int    `json:"schema_version"`
	GeneratedAt   string `json:"generated_at"`
	Scope         string `json:"scope"`
	Format        string `json:"format"`
	Count         int    `json:"count"`
	// Truncated is set when --limit capped the snapshot, so Items may be a
	// prefix of Scope in unspecified server order. Verify then checks only
	// the recorded keys: any other member of Scope is not a real addition.
	Truncated     bool             `json:"truncated,omitempty"`
	ContentSHA256 string           `json:"content_sha256"`
	Items         []exportLockItem `json:"items"`
	// Source and Resources are the schema version 3 additions; see
	// snapshot_archive.go. Both are nil in a version 2 manifest.
	Source    *snapshotSource    `json:"source,omitempty"`
	Resources *snapshotResources `json:"resources,omitempty"`
}

func buildExportLockfile(scope, format string, items []json.RawMessage) (exportLockfile, error) {
	lockItems := make([]exportLockItem, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, raw := range items {
		key := exportItemKey(raw)
		if key == "" {
			return exportLockfile{}, fmt.Errorf("export lockfile: item %d has no key", i)
		}
		// A repeated key means the traversal read a shifting listing, so
		// another record is missing. Certifying that set would publish a
		// manifest for data that never matched the library.
		if _, dup := seen[key]; dup {
			return exportLockfile{}, fmt.Errorf("export lockfile: item %q appears more than once; the library changed while it was read", key)
		}
		seen[key] = struct{}{}
		contentSHA, err := exportItemContentSHA256(raw)
		if err != nil {
			return exportLockfile{}, fmt.Errorf("export lockfile: hashing item %q: %w", key, err)
		}
		lockItems = append(lockItems, exportLockItem{
			Key:           key,
			Version:       exportItemVersion(raw),
			Title:         exportItemTitle(raw),
			ContentSHA256: contentSHA,
		})
	}

	sort.Slice(lockItems, func(i, j int) bool {
		return lockItems[i].Key < lockItems[j].Key
	})

	return exportLockfile{
		SchemaVersion: exportLockfileSchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Scope:         scope,
		Format:        format,
		Count:         len(lockItems),
		ContentSHA256: exportLockItemsSHA256(lockItems),
		Items:         lockItems,
	}, nil
}

// exportLockItemsSHA256 is the manifest's aggregate digest over items sorted by
// key. An item without a content digest contributes its version.
func exportLockItemsSHA256(items []exportLockItem) string {
	hash := sha256.New()
	for _, item := range items {
		if item.ContentSHA256 == "" {
			_, _ = fmt.Fprintf(hash, "%s:%d\n", item.Key, item.Version)
			continue
		}
		_, _ = fmt.Fprintf(hash, "%s:%s\n", item.Key, item.ContentSHA256)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func writeExportLockfile(w io.Writer, lf exportLockfile) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(lf)
}

func readExportLockfile(path string) (exportLockfile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return exportLockfile{}, fmt.Errorf("reading lockfile: %w", err)
	}
	var lf exportLockfile
	if err := json.Unmarshal(raw, &lf); err != nil {
		return exportLockfile{}, fmt.Errorf("decoding lockfile: %w", err)
	}
	if lf.SchemaVersion != 2 && lf.SchemaVersion != 3 {
		return exportLockfile{}, fmt.Errorf("unsupported snapshot manifest schema_version %d; use version 2 or 3", lf.SchemaVersion)
	}
	if err := lf.validateSnapshotBlocks(); err != nil {
		return exportLockfile{}, fmt.Errorf("decoding lockfile: %w", err)
	}
	sort.Slice(lf.Items, func(i, j int) bool {
		return lf.Items[i].Key < lf.Items[j].Key
	})
	// A cut or edited item list would otherwise verify clean: only the
	// entries that remain are compared with the library.
	if lf.Count != len(lf.Items) {
		return exportLockfile{}, fmt.Errorf("manifest item count %d does not match its %d item entries", lf.Count, len(lf.Items))
	}
	if exportLockItemsSHA256(lf.Items) != lf.ContentSHA256 {
		return exportLockfile{}, fmt.Errorf("snapshot manifest item aggregate digest does not match")
	}
	return lf, nil
}

func exportItemKey(raw json.RawMessage) string {
	return jsonStringField(raw, "key")
}

func exportItemTitle(raw json.RawMessage) string {
	var item map[string]any
	if json.Unmarshal(raw, &item) != nil {
		return ""
	}
	return zoteroItemTitle(item)
}

func exportItemVersion(raw json.RawMessage) int {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return 0
	}
	if version, ok := intFromJSONValue(obj["version"]); ok {
		return version
	}
	if dataObj, ok := obj["data"].(map[string]any); ok {
		if version, ok := intFromJSONValue(dataObj["version"]); ok {
			return version
		}
	}
	return 0
}

func intFromJSONValue(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func exportItemContentSHA256(raw json.RawMessage) (string, error) {
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	hasData := false
	if outer, ok := obj.(map[string]any); ok {
		if data, ok := outer["data"]; ok {
			obj = data
			hasData = true
		}
	}
	normalized := normalizeExportItemContent(obj)
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	if !hasData && string(canonical) == "{}" {
		return "", nil
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func normalizeExportItemContent(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			if exportVolatileItemField(key) {
				continue
			}
			out[key] = normalizeExportItemContent(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = normalizeExportItemContent(child)
		}
		return out
	default:
		return v
	}
}

func exportVolatileItemField(key string) bool {
	switch key {
	case "key", "version", "dateAdded", "dateModified":
		return true
	default:
		return false
	}
}
