// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// On-disk cache of provider answers for `items enrich`, so a rerun does not
// ask CrossRef, OpenAlex, Semantic Scholar or Unpaywall again for an item it
// already looked up.
//
// Concurrency (ADR-0005): every entry is an independent replacement
// projection of one provider answer. Nothing a run cached earlier constrains
// what it caches now, so there is no load-mutate-publish sequence to protect
// and no writer lock: a busy entry is never worth refusing a run with exit 9.
// Each write is a temp-file-plus-rename in the entry's own directory, so a
// reader sees either the old complete entry or the new complete one, and when
// two zotio processes cache the same answer the last complete rename wins.
// An entry that cannot be read or decoded is a miss and is overwritten by the
// next answer; the cache never fails a run.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"zotio/internal/cliutil"
)

const (
	// enrichCachePositiveTTL keeps an answer that carried what the lookup was
	// looking for (a matching candidate, a record, an abstract source). Such
	// records rarely change.
	enrichCachePositiveTTL = 30 * 24 * time.Hour
	// enrichCacheNegativeTTL keeps a definite "not found". It is shorter
	// because a DOI registered or indexed next week should be found then.
	enrichCacheNegativeTTL = 7 * 24 * time.Hour
	// enrichCacheDirName is the cache's directory under the data directory.
	enrichCacheDirName = "enrich-cache"
	// enrichCacheFormat versions the entry layout; another value is a miss.
	enrichCacheFormat = 2
)

// Cache modes, as reported in the run summary.
const (
	enrichCacheModeOn      = "on"
	enrichCacheModeRefresh = "refresh"
	// enrichCacheModeReadOnly is an explicit --dry-run: cached answers are
	// read, nothing is written.
	enrichCacheModeReadOnly = "read-only"
	enrichCacheModeOff      = "off"
)

// enrichCacheKey identifies one provider question: the provider, the kind of
// answer the lookup reads (one requested field per kind, so each field keeps
// its own lifetime), and the exact query that was sent.
type enrichCacheKey struct {
	Provider string
	Kind     string
	Identity string
}

func (k enrichCacheKey) String() string {
	return k.Provider + "|" + k.Kind + "|" + k.Identity
}

// enrichCacheEntry is the file format of one cached answer.
type enrichCacheEntry struct {
	Format   int             `json:"format"`
	Key      string          `json:"key"`
	Found    bool            `json:"found"`
	Positive bool            `json:"positive"`
	StoredAt time.Time       `json:"stored_at"`
	Body     json.RawMessage `json:"body,omitempty"`
}

// enrichLookupCache reads and writes cached answers. A nil cache does
// neither.
type enrichLookupCache struct {
	dir  string
	mode string // on, refresh (write only) or read-only

	mu       sync.Mutex
	hits     int
	writes   int
	writeErr error
}

// enrichCacheSummary is the run summary's lookup_cache object.
type enrichCacheSummary struct {
	Mode   string `json:"mode"`
	Hits   int    `json:"hits"`
	Writes int    `json:"writes"`
}

// enrichCacheDir is the cache directory under zotio's data directory, so it
// follows ZOTERO_HOME, ZOTERO_DATA_DIR and XDG_DATA_HOME like other state.
func enrichCacheDir() (string, error) {
	dataDir, err := cliutil.DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, enrichCacheDirName), nil
}

// newEnrichLookupCache opens the cache for mode. It returns nil for
// enrichCacheModeOff.
func newEnrichLookupCache(mode string) (*enrichLookupCache, error) {
	if mode == enrichCacheModeOff {
		return nil, nil
	}
	dir, err := enrichCacheDir()
	if err != nil {
		return nil, err
	}
	return &enrichLookupCache{dir: dir, mode: mode}, nil
}

func (c *enrichLookupCache) path(key enrichCacheKey) string {
	sum := sha256.Sum256([]byte(key.String()))
	name := hex.EncodeToString(sum[:16])
	return filepath.Join(c.dir, name[:2], name+".json")
}

// get returns the entry for key when it is present, decodable, for this key,
// and inside its lifetime at now.
func (c *enrichLookupCache) get(key enrichCacheKey, now time.Time) (enrichCacheEntry, bool) {
	if c == nil || c.mode == enrichCacheModeRefresh || key.Identity == "" {
		return enrichCacheEntry{}, false
	}
	data, err := os.ReadFile(c.path(key))
	if err != nil {
		return enrichCacheEntry{}, false
	}
	var entry enrichCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return enrichCacheEntry{}, false
	}
	if entry.Format != enrichCacheFormat || entry.Key != key.String() || (entry.Found && len(entry.Body) == 0) {
		return enrichCacheEntry{}, false
	}
	ttl := enrichCacheNegativeTTL
	if entry.Positive {
		ttl = enrichCachePositiveTTL
	}
	// A stored time in the future means the clock moved back: expired.
	if age := now.Sub(entry.StoredAt); age < 0 || age > ttl {
		return enrichCacheEntry{}, false
	}
	return entry, true
}

func (c *enrichLookupCache) countHit() {
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
}

// put caches one answer. value is the decoded answer and is stored only when
// found. A write failure is kept for one warning and never fails the run.
func (c *enrichLookupCache) put(key enrichCacheKey, found, positive bool, value any, now time.Time) {
	if c == nil || c.mode == enrichCacheModeReadOnly || key.Identity == "" {
		return
	}
	entry := enrichCacheEntry{Format: enrichCacheFormat, Key: key.String(), Found: found, Positive: positive && found, StoredAt: now.UTC()}
	if found {
		body, err := json.Marshal(value)
		if err != nil {
			c.noteWriteErr(err)
			return
		}
		entry.Body = body
	}
	data, err := json.Marshal(entry)
	if err != nil {
		c.noteWriteErr(err)
		return
	}
	if err := cliutil.AtomicWriteFile(c.path(key), data, 0o600, 0o700); err != nil {
		c.noteWriteErr(err)
		return
	}
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
}

func (c *enrichLookupCache) noteWriteErr(err error) {
	c.mu.Lock()
	if c.writeErr == nil {
		c.writeErr = err
	}
	c.mu.Unlock()
}

// summary reports the cache mode and its hit and write counts.
func (c *enrichLookupCache) summary() enrichCacheSummary {
	if c == nil {
		return enrichCacheSummary{Mode: enrichCacheModeOff}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return enrichCacheSummary{Mode: c.mode, Hits: c.hits, Writes: c.writes}
}

// warning returns the first write failure as a warning line, or "".
func (c *enrichLookupCache) warning() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeErr == nil {
		return ""
	}
	return fmt.Sprintf("could not save provider answers to the lookup cache in %s (the next run asks again): %v", c.dir, c.writeErr)
}

// enrichContactParams are query parameters that identify the operator, not
// the question; they stay out of cache keys.
var enrichContactParams = []string{"mailto", "email"}

// enrichQueryKey keys a provider answer by the request that produced it,
// minus the contact parameters. The guard inputs are not part of it: the
// guards run on the cached candidates.
func enrichQueryKey(provider, kind, rawURL string) enrichCacheKey {
	u, err := url.Parse(rawURL)
	if err != nil {
		return enrichCacheKey{}
	}
	query := u.Query()
	for _, name := range enrichContactParams {
		query.Del(name)
	}
	u.RawQuery = query.Encode()
	u.User = nil
	return enrichCacheKey{Provider: provider, Kind: kind, Identity: u.String()}
}
