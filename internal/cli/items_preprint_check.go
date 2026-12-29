// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type preprintCheckResult struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	ArxivID string `json:"arxiv_id"`
	Status  string `json:"status"`
	DOI     string `json:"doi,omitempty"`
	Venue   string `json:"venue,omitempty"`
	Year    int    `json:"year,omitempty"`
}

// preprintLookupError records one candidate whose provider lookup failed.
type preprintLookupError struct {
	ItemKey string `json:"item_key"`
	ArxivID string `json:"arxiv_id"`
	Error   string `json:"error"`
}

// preprintProviderBody trims a provider response body for error messages.
func preprintProviderBody(body []byte) string {
	return truncate(strings.TrimSpace(string(body)), 200)
}

type crossrefMatch struct {
	DOI   string
	Venue string
	Year  int
}

const (
	arxivAtomQueryURL = "https://export.arxiv.org/api/query"
	// Lower case, for prefix COMPARISON against a DOI of any spelling.
	arxivSelfDOIPrefix = "10.48550/arxiv."
	// Canonical spelling, for CONSTRUCTING a self-DOI. arXiv, Zotero users and
	// this repo's fixtures all write "arXiv"; DataCite lower-cases it in
	// responses. See the note above dataCiteItemFromAttributes in
	// import_datacite.go.
	arxivSelfDOICanonicalPrefix = "10.48550/arXiv."
	crossrefWorksURL            = "https://api.crossref.org/works/"
	crossrefUserAgent           = "zotio/1.0 (+https://github.com/OrgMentem/zotio)"
	crossrefContentType         = "application/json"
)

var (
	arxivURLPattern   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])https?://(?:(?:www|export)\.)?arxiv\.org/(?:abs|pdf)/([a-z-]+/[0-9]{7}|[0-9]{4}\.[0-9]{4,5})(?:v[0-9]+)?(?:\.pdf)?(?:/?$|[?#\s\]\[(),;])`)
	arxivExtraPattern = regexp.MustCompile(`(?i)(?:^|\s)arxiv\s*:\s*([a-z-]+/[0-9]{7}|[0-9]{4}\.[0-9]{4,5})(?:v[0-9]+)?(?:\.pdf)?(?:$|[\s\]\[(),;])`)
	// arxivOwnLine is an Extra line that names the item's own record: it starts
	// with "arXiv", plain or under a label Zotero and its translators write, or
	// it is nothing but an arXiv link.
	arxivOwnLine     = regexp.MustCompile(`(?i)^(?:(?:(?:number|report number|archive ?id|_?eprint|preprint)\s*:\s*)?arxiv\b|(?:url\s*:\s*)?https?://(?:(?:www|export)\.)?arxiv\.org/\S+$)`)
	arxivVersionTail = regexp.MustCompile(`(?i)v[0-9]+$`)
)

func newItemsPreprintCheckCmd(flags *rootFlags) *cobra.Command {
	var flagLimit int

	cmd := &cobra.Command{
		Use:         "preprint-check",
		Short:       "Check arXiv preprints for published CrossRef records",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := requireLiveOnlySource(flags, cmd.CommandPath(), "the live API"); err != nil {
				return err
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}
			candidates, err := firstPreprintCandidates(cmd, flags, fetchArxivPreprintCandidates, c, flagLimit)
			if err != nil {
				return classifyAPIError(err, flags)
			}

			httpClient := &http.Client{Timeout: flags.timeout}
			results := make([]preprintCheckResult, 0, len(candidates))
			var lookupErrors []preprintLookupError
			for i, item := range candidates {
				if i > 0 {
					if err := sleepWithContext(cmd.Context(), 200*time.Millisecond); err != nil {
						return err
					}
				}
				result, err := checkPreprintCandidate(cmd.Context(), item, httpClient)
				if ctxErr := cmd.Context().Err(); ctxErr != nil {
					return ctxErr
				}
				if err != nil {
					lookupErrors = append(lookupErrors, preprintLookupError{ItemKey: zoteroString(item, "key"), ArxivID: ownArxivID(item), Error: err.Error()})
					continue
				}
				results = append(results, result)
			}
			findings := preprintCheckFindings(results)
			scopeFindingCommands(flags, findings)
			if err := printCommandJSON(cmd.OutOrStdout(), FindingsReport{Findings: findings, Errors: lookupErrors}, flags); err != nil {
				return err
			}
			if len(lookupErrors) > 0 {
				// The report above already lists every failed lookup in errors[].
				return markRendered(degradedErr(fmt.Errorf("items preprint-check: %d lookup(s) failed; results incomplete", len(lookupErrors))))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&flagLimit, "limit", 20, "Maximum number of preprints to check")
	// Expose preview-first remediation for published arXiv preprints.
	cmd.AddCommand(newItemsPreprintCheckFixCmd(flags))

	return cmd
}

// checkPreprintCandidate resolves one candidate through the arXiv/CrossRef
// metadata providers. Extracted from the command loop so tests can drive the
// published-to-Finding path with a stub transport; the inter-item sleep stays
// in the command.
func checkPreprintCandidate(ctx context.Context, item map[string]any, httpClient *http.Client) (preprintCheckResult, error) {
	arxivID := ownArxivID(item)
	result := preprintCheckResult{
		Key:     zoteroString(item, "key"),
		Title:   zoteroString(item, "title"),
		ArxivID: arxivID,
		Status:  "preprint",
	}
	match, found, err := lookupCrossrefArxiv(ctx, httpClient, arxivID)
	if err != nil {
		return preprintCheckResult{}, err
	}
	if found {
		result.Status = "published"
		// Already recorded on the item, so there is nothing left to report.
		if watchPreprintRemediated(item, watchPreprintEntry{DOI: match.DOI}) {
			result.Status = "remediated"
		}
		result.DOI = match.DOI
		result.Venue = match.Venue
		result.Year = match.Year
	}
	return result, nil
}

func preprintCheckFindings(results []preprintCheckResult) []Finding {
	findings := make([]Finding, 0)
	for _, result := range results {
		if result.Status != "published" {
			continue
		}
		evidence := map[string]any{
			"arxiv_id": result.ArxivID,
			"doi":      result.DOI,
			"status":   result.Status,
		}
		if result.Venue != "" {
			evidence["venue"] = result.Venue
		}
		if result.Year > 0 {
			evidence["year"] = result.Year
		}
		findings = append(findings, Finding{
			Kind:              "preprint_published",
			Severity:          sevInfo,
			ItemKey:           result.Key,
			Title:             result.Title,
			Evidence:          evidence,
			Source:            FindingSource{Kind: "crossref"},
			Autofixable:       true,
			RecommendedAction: &RecommendedAction{Command: "zotio items preprint-check fix"},
		})
	}
	return findings
}

// firstPreprintCandidates fetches up to limit candidates and says on stderr when
// more were left out: a run always checks the same first ones, so an empty
// result would otherwise read as "none published".
func firstPreprintCandidates(cmd *cobra.Command, flags *rootFlags, fetch func(zoteroGetter, int) ([]map[string]any, error), c zoteroGetter, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		return fetch(c, limit)
	}
	candidates, err := fetch(c, limit+1)
	if err != nil {
		return nil, err
	}
	checkable := 0
	for _, item := range candidates {
		if ownArxivID(item) != "" {
			checkable++
		}
	}
	if checkable > limit {
		// The fetch stops at the candidate that exceeds the limit.
		candidates = candidates[:len(candidates)-1]
		if !flags.quiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "note: only the first %d arXiv preprints are checked; use --limit N for more (0 = all)\n", limit)
		}
	}
	return candidates, nil
}

// fetchArxivPreprintCandidates preserves arXiv-ID filtering for detection.
func fetchArxivPreprintCandidates(c zoteroGetter, limit int) ([]map[string]any, error) {
	return fetchPreprintCheckCandidates(c, limit, true)
}

// fetchPreprintCheckFixCandidates returns raw candidates so no_arxiv_id skips are visible without changing detect output.
func fetchPreprintCheckFixCandidates(c zoteroGetter, limit int) ([]map[string]any, error) {
	return fetchPreprintCheckCandidates(c, limit, false)
}

// fetchPreprintCheckCandidates shares paging/deduping while allowing fix to
// report no_arxiv_id skips. Only bibliographic items are candidates, and limit
// counts those with an arXiv ID, the ones a run looks up, so preprints from
// other servers cannot use it up. Each source is paged until the limit is met
// or it is exhausted; zero or negative means no cap.
func fetchPreprintCheckCandidates(c zoteroGetter, limit int, requireArxivID bool) ([]map[string]any, error) {
	const pageSize = 100
	admit := func(item map[string]any) bool { return !requireArxivID || ownArxivID(item) != "" }
	sources := []struct {
		path   string
		params map[string]string
		admit  func(map[string]any) bool
	}{
		{"/items", map[string]string{"itemType": "preprint"}, admit},
		// Zotero's default quick search reads only title, creator and year.
		// qmode=everything adds every field on the desktop, but only full
		// text on the Web API, so an ID held in URL or Extra alone can still
		// be missed there. /items/top keeps child PDFs that merely cite arXiv
		// out of the pages. A hit does not make an item a preprint: it has to
		// name its own arXiv record and carry no published DOI.
		{"/items/top", map[string]string{"q": "arxiv", "qmode": "everything"}, isUnpublishedArxivRecord},
	}
	seen := map[string]bool{}
	candidates := make([]map[string]any, 0)
	checkable := 0
	for _, source := range sources {
		params := cloneStringMap(source.params)
		params["limit"] = strconv.Itoa(pageSize)
		for start := 0; ; start += pageSize {
			params["start"] = strconv.Itoa(start)
			data, err := c.Get(source.path, params)
			if err != nil {
				return nil, err
			}
			items, err := decodeZoteroItems(data)
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				key := zoteroString(item, "key")
				if key == "" || seen[key] || !watchPreprintParentItem(item) {
					continue
				}
				if !source.admit(item) {
					continue
				}
				seen[key] = true
				candidates = append(candidates, item)
				if ownArxivID(item) == "" {
					continue
				}
				if checkable++; checkable == limit {
					return candidates, nil
				}
			}
			if len(items) < pageSize {
				break
			}
		}
	}
	return candidates, nil
}

// ownArxivID returns the arXiv ID of the item itself: its URL, a line of Extra
// that names its own record (arxivOwnLine), or its archive fields. An ID inside a sentence of
// Extra ("Comment on arXiv:…") can belong to another paper.
func ownArxivID(item map[string]any) string {
	if id := extractArxivIDFromString(zoteroString(item, "url")); id != "" {
		return id
	}
	for _, line := range strings.Split(zoteroString(item, "extra"), "\n") {
		line = strings.TrimSpace(line)
		if arxivOwnLine.MatchString(line) {
			if id := extractArxivIDFromString(line); id != "" {
				return id
			}
		}
	}
	for _, field := range []string{"archiveID", "repository"} {
		if id := extractArxivIDFromString(zoteroString(item, field)); id != "" {
			return id
		}
	}
	return ""
}

// isUnpublishedArxivRecord reports an item that is an arXiv record and holds
// no DOI other than arXiv's own, in the DOI field or in a "DOI:" line of Extra.
func isUnpublishedArxivRecord(item map[string]any) bool {
	if ownArxivID(item) == "" {
		return false
	}
	for _, doi := range append(extraDOIs(zoteroString(item, "extra")), zoteroString(item, "DOI")) {
		if doi = normalizeDOI(doi); doi != "" && !isArxivSelfDOI(doi) {
			return false
		}
	}
	return true
}

func extractArxivIDFromString(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	for _, pattern := range []*regexp.Regexp{arxivURLPattern, arxivExtraPattern} {
		matches := pattern.FindStringSubmatch(value)
		if len(matches) > 1 {
			return normalizeArxivID(matches[1])
		}
	}
	return ""
}

func normalizeArxivID(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimSuffix(id, ".pdf")
	return arxivVersionTail.ReplaceAllString(id, "")
}

func lookupCrossrefArxiv(ctx context.Context, httpClient *http.Client, arxivID string) (crossrefMatch, bool, error) {
	arxivID = normalizeArxivID(arxivID)
	if arxivID == "" {
		return crossrefMatch{}, false, nil
	}
	doi, found, err := lookupArxivExternalDOI(ctx, httpClient, arxivID)
	if err != nil || !found {
		return crossrefMatch{}, false, err
	}
	return lookupCrossrefDOI(ctx, httpClient, doi)
}

type arxivAtomFeed struct {
	XMLName xml.Name         `xml:"feed"`
	Entries []arxivAtomEntry `xml:"entry"`
}

type arxivAtomEntry struct {
	ID    string          `xml:"id"`
	DOI   string          `xml:"doi"`
	Links []arxivAtomLink `xml:"link"`
}

type arxivAtomLink struct {
	Title string `xml:"title,attr"`
	Href  string `xml:"href,attr"`
}

func lookupArxivExternalDOI(ctx context.Context, httpClient *http.Client, arxivID string) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, arxivAtomQueryURL, nil)
	if err != nil {
		return "", false, err
	}
	q := req.URL.Query()
	q.Set("id_list", arxivID)
	req.URL.RawQuery = q.Encode()
	req.Header.Set("User-Agent", crossrefUserAgent)

	resp, err := sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
	if err != nil {
		return "", false, fmt.Errorf("querying arXiv metadata for %s: %w", arxivID, err)
	}
	defer resp.Body.Close()
	// Cap external arXiv Atom responses before buffering them for XML parsing.
	body, err := readCappedExternalBody(resp.Body, 4<<20)
	if err != nil {
		return "", false, fmt.Errorf("reading arXiv metadata for %s: %w", arxivID, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("arXiv metadata lookup for %s returned HTTP %d: %s", arxivID, resp.StatusCode, preprintProviderBody(body))
	}

	var feed arxivAtomFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return "", false, fmt.Errorf("parsing arXiv metadata for %s: %w", arxivID, err)
	}
	// A 2xx feed with no entry at all says nothing about the paper. Reading it
	// as "no external DOI" reports a published preprint as still unpublished
	// and, in watch, caches that answer for the whole recheck horizon. Only an
	// entry that is present and carries no external DOI means "still a
	// preprint". import_identifiers.go treats an empty id_list answer the same
	// way.
	if len(feed.Entries) == 0 {
		return "", false, fmt.Errorf("arXiv metadata lookup for %s returned no entries; cannot tell whether it was published", arxivID)
	}
	if len(feed.Entries) != 1 {
		return "", false, fmt.Errorf("arXiv metadata lookup for %s returned %d entries", arxivID, len(feed.Entries))
	}
	entry := feed.Entries[0]
	// arXiv also returns errors as Atom entries with an /api/errors id.
	_, returned, ok := strings.Cut(entry.ID, "/abs/")
	if !ok || !strings.EqualFold(arxivPaperID(returned), arxivPaperID(arxivID)) {
		return "", false, fmt.Errorf("arXiv answered %s with entry %q", arxivID, entry.ID)
	}
	doi := externalDOIFromArxivEntry(entry)
	return doi, doi != "", nil
}

func externalDOIFromArxivEntry(entry arxivAtomEntry) string {
	candidates := []string{entry.DOI}
	for _, link := range entry.Links {
		if strings.EqualFold(strings.TrimSpace(link.Title), "doi") {
			candidates = append(candidates, link.Href)
		}
	}
	for _, candidate := range candidates {
		doi := normalizeDOI(candidate)
		if doi == "" || isArxivSelfDOI(doi) {
			continue
		}
		return doi
	}
	return ""
}

func lookupCrossrefDOI(ctx context.Context, httpClient *http.Client, doi string) (crossrefMatch, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, crossrefWorksURL+url.PathEscape(doi), nil)
	if err != nil {
		return crossrefMatch{}, false, err
	}
	req.Header.Set("Accept", crossrefContentType)
	req.Header.Set("User-Agent", crossrefUserAgent)

	resp, err := sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
	if err != nil {
		return crossrefMatch{}, false, fmt.Errorf("querying CrossRef for DOI %s: %w", doi, err)
	}
	defer resp.Body.Close()
	// Cap external CrossRef responses before buffering them for JSON parsing.
	body, err := readCappedExternalBody(resp.Body, 4<<20)
	if err != nil {
		return crossrefMatch{}, false, fmt.Errorf("reading CrossRef response for DOI %s: %w", doi, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return crossrefMatch{}, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return crossrefMatch{}, false, fmt.Errorf("CrossRef lookup for DOI %s returned HTTP %d: %s", doi, resp.StatusCode, preprintProviderBody(body))
	}

	var decoded struct {
		Status  string       `json:"status"`
		Message crossRefWork `json:"message"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return crossrefMatch{}, false, fmt.Errorf("parsing CrossRef response for DOI %s: %w", doi, err)
	}
	// A fallback to the requested DOI would turn even a 200 error envelope
	// into a publication that fix could write and watch could cache.
	work := decoded.Message
	match := crossrefMatch{DOI: normalizeDOI(work.DOI)}
	if (decoded.Status != "" && decoded.Status != "ok") || match.DOI == "" {
		return crossrefMatch{}, false, fmt.Errorf("CrossRef returned no work for DOI %s", doi)
	}
	if len(work.ContainerTitle) > 0 {
		match.Venue = work.ContainerTitle[0]
	}
	if len(work.Published.DateParts) > 0 && len(work.Published.DateParts[0]) > 0 {
		match.Year = work.Published.DateParts[0][0]
	}
	return match, true, nil
}

// normalizeDOI strips the wrappers a DOI is commonly stored in: quotes, a
// doi.org resolver URL (with or without a scheme, with or without www. or
// dx.), and a doi: prefix. It never lowercases; callers that compare DOIs do.
//
// A resolver URL rewritten by a library proxy counts too: EZproxy's host form
// appends the proxy domain to the original host, so a DOI copied while signed
// in is stored as http://dx.doi.org.ezproxy.example.edu/10.1037/x.
func normalizeDOI(value string) string {
	doi := strings.TrimSpace(value)
	doi = strings.Trim(doi, "\"'<>")
	if parsed, err := url.Parse(doi); err == nil && isDOIResolverHost(parsed.Hostname()) {
		doi = strings.TrimPrefix(parsed.Path, "/")
	}
	lower := strings.ToLower(doi)
	for _, prefix := range []string{"https://doi.org/", "http://doi.org/", "https://dx.doi.org/", "http://dx.doi.org/", "doi.org/", "dx.doi.org/", "www.doi.org/", "doi:"} {
		if strings.HasPrefix(lower, prefix) {
			doi = doi[len(prefix):]
			break
		}
	}
	doi = strings.TrimSpace(doi)
	doi = strings.Trim(doi, "\"'<>")
	return strings.TrimRight(doi, ".,;")
}

// isDOIResolverHost reports whether host is the DOI resolver, directly or
// behind a host-rewriting library proxy.
func isDOIResolverHost(host string) bool {
	host = strings.ToLower(host)
	for _, resolver := range []string{"doi.org", "dx.doi.org", "www.doi.org"} {
		if host == resolver || strings.HasPrefix(host, resolver+".") {
			return true
		}
	}
	return false
}

func isArxivSelfDOI(doi string) bool {
	return strings.HasPrefix(strings.ToLower(doi), arxivSelfDOIPrefix)
}
