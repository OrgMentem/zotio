// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package update discovers newer zotio releases without collecting user data.
package update

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"zotio/internal/cliutil"
)

const (
	defaultReleasesURL = "https://api.github.com/repos/OrgMentem/zotio/releases/latest"
	// ReleasesPageURL is the stable browser URL for zotio releases.
	ReleasesPageURL = "https://github.com/OrgMentem/zotio/releases/latest"
	cacheName       = "update-cache.json"
	checkInterval   = 24 * time.Hour
)

// Info describes the latest zotio release known to the checker.
type Info struct {
	LatestVersion string
	URL           string
	CheckedAt     time.Time
	// Stale means a refresh was attempted and failed, so this is the last-known
	// release metadata (CheckedAt says how old), not a current answer.
	Stale bool
}

// Options configures a Checker. ReleasesURL, Client, and Now make checks
// deterministic in tests; production callers normally use New.
type Options struct {
	DataDir     string
	ReleasesURL string
	Client      *http.Client
	Now         func() time.Time
}

// Checker caches public release metadata in zotio's cache directory.
type Checker struct {
	dataDir     string
	releasesURL string
	client      *http.Client
	now         func() time.Time
	mu          sync.Mutex
}

type cacheEntry struct {
	ETag          string    `json:"etag,omitempty"`
	LatestVersion string    `json:"latest_version,omitempty"`
	URL           string    `json:"url,omitempty"`
	CheckedAt     time.Time `json:"checked_at,omitempty"`
}

type release struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
}

// New creates a checker for the public Zotio GitHub releases endpoint.
func New(dataDir string) *Checker {
	return NewWithOptions(Options{DataDir: dataDir})
}

// NewWithOptions creates a checker with explicit transport and clock seams.
func NewWithOptions(options Options) *Checker {
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	releasesURL := options.ReleasesURL
	if releasesURL == "" {
		releasesURL = defaultReleasesURL
	}
	return &Checker{
		dataDir:     options.DataDir,
		releasesURL: releasesURL,
		client:      client,
		now:         now,
	}
}

// Check returns cached release metadata or refreshes it with one anonymous GET.
// Network, cache, status, and decoding failures are deliberately soft: callers
// receive any prior cached result (or nil), never an error to surface to users.
func (c *Checker) Check(ctx context.Context) (*Info, error) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	cached := c.readCache()
	now := c.now().UTC()
	if checkedRecently(cached.CheckedAt, now) {
		return cached.info(), nil
	}
	// From here on a refresh is due. Any fallback to the cache below is a
	// failed refresh and says so instead of passing as a current answer.
	stale := func() *Info {
		info := cached.info()
		if info != nil {
			info.Stale = true
		}
		return info
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.releasesURL, nil)
	if err != nil {
		return stale(), nil
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if cached.ETag != "" {
		req.Header.Set("If-None-Match", cached.ETag)
	}
	response, err := c.client.Do(req)
	if err != nil {
		return stale(), nil
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotModified {
		if cached.info() == nil {
			return nil, nil
		}
		cached.CheckedAt = now
		_ = c.writeCache(cached)
		return cached.info(), nil
	}
	if response.StatusCode != http.StatusOK {
		return stale(), nil
	}

	var latest release
	if err := json.NewDecoder(response.Body).Decode(&latest); err != nil {
		return stale(), nil
	}
	latest.TagName = strings.TrimPrefix(latest.TagName, "v")
	if latest.TagName == "" || latest.HTMLURL == "" {
		return stale(), nil
	}

	cached.ETag = response.Header.Get("ETag")
	cached.LatestVersion = latest.TagName
	cached.URL = latest.HTMLURL
	cached.CheckedAt = now
	_ = c.writeCache(cached)
	return cached.info(), nil
}

// IsNewer reports whether latest is newer than current. Development builds do
// not have a release version and must never be described as behind.
func IsNewer(latest, current string) bool {
	if IsDevelopmentVersion(current) {
		return false
	}
	return compareVersion(latest, current) > 0
}

// sourceBuildVersion matches what `git describe --tags --always --dirty`
// stamps on a build that is not a release: commits after a tag, a dirty tree,
// or a bare commit hash. As SemVer the suffix would read as a pre-release, so
// 0.35.0-31-gd9bde7a would rank below the 0.35.0 it was built after.
var sourceBuildVersion = regexp.MustCompile(`-\d+-g[0-9a-f]+$|-dirty$|^[0-9a-f]{7,40}$`)

// IsDevelopmentVersion reports whether version is zotio's unstamped build
// default or a build from source between releases. It is exported so callers can
// avoid an unnecessary request entirely.
func IsDevelopmentVersion(version string) bool {
	version = strings.ToLower(strings.TrimSpace(version))
	switch version {
	case "", "dev", "devel", "development":
		return true
	default:
		return sourceBuildVersion.MatchString(version)
	}
}

// UpgradeHint returns the channel-appropriate update instruction.
func UpgradeHint(executable, releaseURL string) string {
	if isHomebrewExecutable(executable) {
		return "brew upgrade zotio"
	}
	return releaseURL
}

// compareVersion orders release versions by numeric core segments, then by
// SemVer pre-release precedence: 1.2.3-rc.1 < 1.2.3. Build metadata is ignored.
func compareVersion(left, right string) int {
	parse := func(value string) (core []string, pre string) {
		value = strings.TrimPrefix(value, "v")
		value = strings.SplitN(value, "+", 2)[0]
		value, pre, _ = strings.Cut(value, "-")
		return strings.Split(value, "."), pre
	}
	a, aPre := parse(left)
	b, bPre := parse(right)
	for i := range max(len(a), len(b)) {
		var leftRaw, rightRaw string
		if i < len(a) {
			leftRaw = a[i]
		}
		if i < len(b) {
			rightRaw = b[i]
		}
		leftPart, _ := strconv.Atoi(leftRaw)
		rightPart, _ := strconv.Atoi(rightRaw)
		if leftPart < rightPart {
			return -1
		}
		if leftPart > rightPart {
			return 1
		}
	}
	return comparePrerelease(aPre, bPre)
}

// comparePrerelease applies SemVer 2.0.0 §11 precedence to pre-release tags.
// An empty tag is a release and outranks any pre-release of the same core.
func comparePrerelease(left, right string) int {
	switch {
	case left == right:
		return 0
	case left == "":
		return 1
	case right == "":
		return -1
	}
	a, b := strings.Split(left, "."), strings.Split(right, ".")
	for i := range min(len(a), len(b)) {
		leftNum, leftErr := strconv.ParseUint(a[i], 10, 64)
		rightNum, rightErr := strconv.ParseUint(b[i], 10, 64)
		switch {
		case leftErr == nil && rightErr == nil:
			if leftNum != rightNum {
				if leftNum < rightNum {
					return -1
				}
				return 1
			}
		case leftErr == nil:
			return -1
		case rightErr == nil:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// isHomebrewExecutable reports whether Homebrew installed the executable. Its
// bin directory holds links into Cellar or Caskroom; /usr/local/bin is also
// where people unpack a release by hand, so the prefix alone proves nothing.
func isHomebrewExecutable(executable string) bool {
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	path := filepath.ToSlash(filepath.Clean(executable))
	return strings.Contains(path, "/Cellar/") || strings.Contains(path, "/Caskroom/")
}

func (c *Checker) cachePath() string {
	return filepath.Join(c.dataDir, cacheName)
}

func (c *Checker) readCache() cacheEntry {
	data, err := os.ReadFile(c.cachePath())
	if err != nil {
		return cacheEntry{}
	}
	var cached cacheEntry
	if json.Unmarshal(data, &cached) != nil {
		return cacheEntry{}
	}
	return cached
}

func (c *Checker) writeCache(cached cacheEntry) error {
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.dataDir, 0o700); err != nil {
		return err
	}
	return cliutil.AtomicWriteFile(c.cachePath(), data, 0o600, 0o700)
}

func (cached cacheEntry) info() *Info {
	if cached.LatestVersion == "" || cached.URL == "" {
		return nil
	}
	return &Info{
		LatestVersion: cached.LatestVersion,
		URL:           cached.URL,
		CheckedAt:     cached.CheckedAt,
	}
}

func checkedRecently(then, now time.Time) bool {
	// A check stamped in the future means the clock moved back; recheck.
	age := now.Sub(then)
	return !then.IsZero() && age >= 0 && age < checkInterval
}
