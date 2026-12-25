// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zotio/internal/cache"
	"zotio/internal/cliutil"
)

const providerCacheTTL = 7 * 24 * time.Hour

// providerErrorBodyLimit keeps upstream error details useful without letting a
// provider amplify one failed request into megabytes of manifest and terminal
// output. No caller parses these details.
const providerErrorBodyLimit = 512

// SanitizeForTerminal exposes the CLI's terminal-safety boundary to the binary
// entry point. Structured output keeps its normal encoding.
func SanitizeForTerminal(s string) string {
	return sanitizeForTerminal(s)
}

const (
	providerCOCI            = "coci"
	providerSemanticScholar = "semantic_scholar"
	providerCrossRef        = "crossref"
	providerOpenAlex        = "openalex"
	providerDataCite        = "datacite"
)

type providerJSONCache struct {
	store  *cache.Store
	bypass bool
}

func newProviderJSONCache(noCache bool) *providerJSONCache {
	if noCache {
		return &providerJSONCache{bypass: true}
	}
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" || !filepath.IsAbs(dir) {
		return &providerJSONCache{bypass: true}
	}
	return &providerJSONCache{store: cache.New(filepath.Join(dir, "zotio", "providers"), providerCacheTTL)}
}

func (pc *providerJSONCache) get(provider, rawURL string) (json.RawMessage, bool) {
	if pc == nil || pc.bypass || pc.store == nil {
		return nil, false
	}
	return pc.store.Get(provider + "|" + rawURL)
}

func (pc *providerJSONCache) set(provider, rawURL string, body json.RawMessage) {
	if pc == nil || pc.bypass || pc.store == nil {
		return
	}
	if err := pc.store.Set(provider+"|"+rawURL, body); err != nil {
		fmt.Fprintf(os.Stderr, "warning: caching %s provider response failed: %v\n", provider, err)
	}
}

// providerRateLimitAttempts bounds the requests one provider read makes while
// the provider answers 429.
const providerRateLimitAttempts = 4

// providerRetrySleep waits out a provider's Retry-After; a test seam.
var providerRetrySleep = sleepWithContext

func getCappedProviderJSON(ctx context.Context, httpClient *http.Client, provider string, rawURL string, pc *providerJSONCache, out any) error {
	if cached, ok := pc.get(provider, rawURL); ok {
		if err := json.Unmarshal(cached, out); err == nil {
			return nil
		}
	}

	var resp *http.Response
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", crossrefContentType)
		req.Header.Set("User-Agent", crossrefUserAgent)
		resp, err = sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= providerRateLimitAttempts {
			break
		}
		// A provider that throttles one request of a fan-out answers the
		// retry once its window passes; failing the whole run on it left a
		// manifest entry unresolved for no lasting reason.
		wait, _ := cliutil.RetryAfterOrFallback(resp)
		// Closed unread: a throttled body is not worth waiting for, and a
		// stalled one would spend the request timeout before the retry.
		_ = resp.Body.Close()
		if err := providerRetrySleep(ctx, wait); err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(providerErrorBodyLimit+1)))
		if err != nil {
			return err
		}
		truncated := len(body) > providerErrorBodyLimit
		if truncated {
			body = body[:providerErrorBodyLimit]
		}
		message := strings.TrimSpace(string(body))
		if truncated {
			message += "... (truncated)"
		}
		return &httpStatusError{Code: resp.StatusCode, Body: message}
	}
	body, err := readCappedExternalBody(resp.Body, 4<<20)
	if err != nil {
		return err
	}
	err = json.Unmarshal(body, out)
	if partial, ok := out.(interface{ incomplete() bool }); !ok || !partial.incomplete() {
		pc.set(provider, rawURL, json.RawMessage(body))
	}
	return err
}
