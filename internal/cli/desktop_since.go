// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"zotio/internal/cliutil"
	"zotio/internal/store"
)

// The local API of Zotero 7 to 9 compares `since` with the version zotero.org
// gave an object. A local save leaves that version alone and a new object has
// version 0, so a filtered listing omits every change Zotero has not uploaded.
// Zotero 10 compares with a client version that every local change raises.

// desktopSinceFixedMajor is the first Zotero whose `since` sees local changes.
const desktopSinceFixedMajor = 10

// syncDefaultPageCapContextKey marks a sync whose --max-pages is the default
// rather than the caller's choice.
type syncDefaultPageCapContextKey struct{}

// desktopSinceMissesLocalChanges reports whether a `since` listing of resource
// on this plane can omit local changes. Zotero names its version on every
// response; a version that cannot be read counts as old, because reading
// everything is always correct. Tags carry no version of their own and keep
// their own rules.
func desktopSinceMissesLocalChanges(ctx context.Context, c syncHTTPClient, resource string) bool {
	if listingKeyParam(resource) == "" || !isLocalZoteroAPI(c.Plane()) {
		return false
	}
	headerClient, ok := c.(syncHeaderHTTPClient)
	if !ok {
		return true
	}
	// Saved searches are the cheapest listing: Zotero loads a whole item
	// listing before it applies limit.
	_, version, err := headerClient.GetWithHeaderContext(ctx, "/searches", map[string]string{"limit": "1"}, "X-Zotero-Version")
	return err != nil || !desktopSinceSeesLocalChanges(version)
}

func desktopSinceSeesLocalChanges(version string) bool {
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	n, err := strconv.Atoi(major)
	return err == nil && n >= desktopSinceFixedMajor
}

// tailLocalSeen maps the key of each object a tail feed last listed to a
// fingerprint of its data. Against an old desktop tail reads the whole listing
// on every poll, and this is what tells a change from an unchanged object.
type tailLocalSeen map[string]string

// tailLocalSeenPath keys the record like the cursor: by database, resource and
// API source. SQLite reports the file with symlinks resolved.
func tailLocalSeenPath(ctx context.Context, db *store.Store, resource, source string) (string, error) {
	var dbPath string
	if err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&dbPath); err != nil {
		return "", fmt.Errorf("resolving the local database path: %w", err)
	}
	sum := sha256.Sum256([]byte(source))
	return dbPath + ".tail-seen-" + resource + "-" + hex.EncodeToString(sum[:8]) + ".json", nil
}

// loadTailLocalSeen returns nil when no record exists.
func loadTailLocalSeen(path string) (tailLocalSeen, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the last listing %s: %w", path, err)
	}
	var seen tailLocalSeen
	if err := json.Unmarshal(data, &seen); err != nil {
		return nil, fmt.Errorf("parsing the last listing %s: %w; delete it to start from the stored version cursor", path, err)
	}
	return seen, nil
}

func saveTailLocalSeen(path string, seen tailLocalSeen) error {
	data, err := json.Marshal(seen)
	if err != nil {
		return err
	}
	if err := cliutil.AtomicWriteDurableFile(path, append(data, '\n'), 0o600, 0o700); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// tailFingerprint hashes the editable data of an object. The envelope is left
// out: its child count changes without a change to the object itself.
func tailFingerprint(raw json.RawMessage) string {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &envelope) == nil && len(envelope.Data) > 0 {
		raw = envelope.Data
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// changed reports whether a listed object is an event. Without a record of an
// earlier listing only versions can tell, as `since` did; objects Zotero never
// uploaded (version 0) are included, so one of them can repeat once.
func (seen tailLocalSeen) changed(key, fingerprint string, obj map[string]any, cursor int) bool {
	if seen != nil {
		return seen[key] != fingerprint
	}
	version, ok := store.LookupFieldValue(obj, "version").(float64)
	return !ok || version == 0 || int(version) > cursor
}
