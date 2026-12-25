// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Add PMID, arXiv, and ISBN import adapters.

package cli

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var importPubMedBase = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"
var importArxivBase = "https://export.arxiv.org/api"
var importOpenLibraryBase = "https://openlibrary.org"

var (
	pmidArgPattern      = regexp.MustCompile(`^[0-9]+$`)
	arxivNewPattern     = regexp.MustCompile(`^[0-9]{4}\.[0-9]{4,5}(v[0-9]+)?$`)
	arxivOldPattern     = regexp.MustCompile(`^[a-z-]+(\.[A-Za-z]{2})?/[0-9]{7}(v[0-9]+)?$`)
	arxivVersionPattern = regexp.MustCompile(`v[0-9]+$`)
	// pubmedInitialsPattern matches eSummary initials: capitals, each with at
	// most one lowercase letter ("IuA" for a transliterated name).
	pubmedInitialsPattern = regexp.MustCompile(`^(\p{Lu}\p{Ll}?[.-]?)+$`)
	pubmedSuffixPattern   = regexp.MustCompile(`^(?:Jr|Sr)\.?$|^(?:2nd|3rd|[4-9]th|II|III|IV)$`)
)

// validateImportDestination checks that a --to destination is a Zotero
// collection key. An empty value means no destination.
func validateImportDestination(to string) error {
	if strings.TrimSpace(to) == "" {
		return nil
	}
	return validateKeyArg("collection", strings.TrimSpace(to))
}

// validatePMIDArg rejects a PubMed ID that is not all digits, before any
// network call.
func validatePMIDArg(pmid string) error {
	if !pmidArgPattern.MatchString(pmid) {
		return usageErr(fmt.Errorf("invalid PubMed ID %q: expected digits only, for example 31452104", pmid))
	}
	return nil
}

// validateArxivIDArg rejects an arXiv ID that has neither the new
// (YYMM.NNNNN) nor the old (archive/NNNNNNN) form, before any network call.
func validateArxivIDArg(id string) error {
	if !arxivNewPattern.MatchString(id) && !arxivOldPattern.MatchString(id) {
		return usageErr(fmt.Errorf("invalid arXiv ID %q: expected 2101.00001 or hep-th/9901001 (optionally with a version suffix)", id))
	}
	return nil
}

// validateISBNArg rejects a value that is not a well-formed ISBN-10 or
// ISBN-13 (hyphens and spaces allowed), before any network call.
func validateISBNArg(isbn string) error {
	digits := strings.NewReplacer("-", "", " ", "").Replace(isbn)
	valid := false
	switch len(digits) {
	case 10:
		sum := 0
		valid = true
		for i, r := range digits {
			var v int
			switch {
			case r >= '0' && r <= '9':
				v = int(r - '0')
			case (r == 'X' || r == 'x') && i == 9:
				v = 10
			default:
				valid = false
			}
			sum += v * (10 - i)
		}
		valid = valid && sum%11 == 0
	case 13:
		sum := 0
		valid = true
		for i, r := range digits {
			if r < '0' || r > '9' {
				valid = false
				break
			}
			v := int(r - '0')
			if i%2 == 1 {
				v *= 3
			}
			sum += v
		}
		valid = valid && sum%10 == 0 && (strings.HasPrefix(digits, "978") || strings.HasPrefix(digits, "979"))
	}
	if !valid {
		return usageErr(fmt.Errorf("invalid ISBN %q: expected a valid ISBN-10 or ISBN-13", isbn))
	}
	return nil
}

type arxivFeed struct {
	Entries []arxivEntry `xml:"entry"`
}

type arxivEntry struct {
	Title     string        `xml:"title"`
	Summary   string        `xml:"summary"`
	Published string        `xml:"published"`
	Authors   []arxivAuthor `xml:"author"`
	ID        string        `xml:"id"`
	DOI       string        `xml:"http://arxiv.org/schemas/atom doi"`
}

type arxivAuthor struct {
	Name string `xml:"name"`
}

// Register PubMed ID import as a reviewable Zotero item create.
func newImportPmidCmd(flags *rootFlags) *cobra.Command {
	var flagCollection string
	var flagFetchPDF bool

	cmd := &cobra.Command{
		Use:   "pmid <pmid>",
		Short: "Import a journal article from PubMed metadata",
		Long: `Import a journal article from PubMed metadata.

The item previews by default and is created only under --yes; --dry-run always
wins over --yes.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pmid := args[0]
			if err := validatePMIDArg(pmid); err != nil {
				return err
			}
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}
			item, err := fetchPubMedItem(cmd, flags.timeout, pmid)
			if err != nil {
				return providerErr(err)
			}
			addImportCollection(item, flagCollection)

			return runSingleItemCreate(cmd, flags, singleItemCreate{
				operation: "import.pmid",
				key:       pmid,
				source:    "PubMed (" + pmid + ")",
				item:      item,
				fetchPDF:  flagFetchPDF,
			})
		},
	}
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add the item to")
	cmd.Flags().BoolVar(&flagFetchPDF, "fetch-pdf", false, "Attach an open-access PDF via Zotero's desktop resolver (requires --via connector)")

	return cmd
}

// Fetch PubMed eSummary JSON and map it to a Zotero journalArticle.
func fetchPubMedItem(cmd *cobra.Command, timeout time.Duration, pmid string) (map[string]any, error) {
	if pmid == "" {
		return nil, fmt.Errorf("PubMed ID is required")
	}

	endpoint := importPubMedBase + "/esummary.fcgi?db=pubmed&retmode=json&id=" + url.QueryEscape(pmid)
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("creating PubMed request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "zotio/1.0.0")

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Timeout: timeout}, false).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching PubMed metadata: %w", err)
	}
	defer resp.Body.Close()

	body, err := readCappedExternalBody(resp.Body, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("reading PubMed response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, notFoundErr(fmt.Errorf("PubMed ID not found: %s", pmid))
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("PubMed request failed: HTTP %d", resp.StatusCode)
	}

	// NCBI reports throttling and other failures inside an HTTP 200 body, as
	// a top-level "error" or a per-record "error". A throttle is a provider
	// failure the caller can retry, never a missing PMID.
	var decoded struct {
		Error  any            `json:"error"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("parsing PubMed response: %w", err)
	}
	if decoded.Error != nil {
		return nil, pubmedSummaryError(decoded.Error)
	}
	rec, ok := decoded.Result[pmid].(map[string]any)
	if !ok || len(rec) == 0 {
		return nil, notFoundErr(fmt.Errorf("PubMed ID not found: %s", pmid))
	}
	if msg := importIdentifierString(rec["error"]); msg != "" {
		if pubmedMissingDocRE.MatchString(msg) {
			return nil, notFoundErr(fmt.Errorf("PubMed ID not found: %s", pmid))
		}
		return nil, pubmedSummaryError(msg)
	}
	if uid := importIdentifierString(rec["uid"]); uid != pmid {
		return nil, apiErr(fmt.Errorf("PubMed answered PMID %s with record %q; not importing another article", pmid, uid))
	}
	if importIdentifierString(rec["title"]) == "" {
		return nil, apiErr(fmt.Errorf("PubMed record %s has no title; not importing an empty article", pmid))
	}
	return pubmedItemFromSummary(rec, pmid), nil
}

func pubmedSummaryError(detail any) error {
	err := fmt.Errorf("PubMed: %v", detail)
	if msg, ok := detail.(string); ok && strings.Contains(strings.ToLower(msg), "rate limit exceeded") {
		return rateLimitErr(err)
	}
	return apiErr(err)
}

// Convert a PubMed eSummary record into a Zotero journalArticle map.
//
// The PMID goes in the item's own `PMID` field, which Zotero carries as a
// first-class field on journalArticle (confirmed live against both
// /api/itemTypeFields and a Web API write). An earlier version of this
// function wrote "PMID: <id>" into Extra instead, on the belief that no such
// field existed. Measured on 2026-09-15, that is worse than merely redundant:
// the desktop connector — the default route while Zotero is running — parses
// a recognized Extra token out into its real field and leaves Extra empty, so
// the token the importer wrote survived only on the Web API route, and only
// as a stale duplicate of a field the UI shows separately.
func pubmedItemFromSummary(rec map[string]any, pmid string) map[string]any {
	item := map[string]any{"itemType": "journalArticle"}
	if pmid = strings.TrimSpace(pmid); pmid != "" {
		item["PMID"] = pmid
	}
	// eSummary escapes the markup inside a title ("&lt;i&gt;Ex Vivo&lt;/i&gt;").
	if title := html.UnescapeString(importIdentifierString(rec["title"])); title != "" {
		item["title"] = title
	}
	if creators := pubmedCreators(rec["authors"]); len(creators) > 0 {
		item["creators"] = creators
	}
	if pubdate := importIdentifierString(rec["pubdate"]); pubdate != "" {
		item["date"] = pubdate
	}
	if journal := html.UnescapeString(importIdentifierString(rec["fulljournalname"])); journal != "" {
		item["publicationTitle"] = journal
	} else if source := html.UnescapeString(importIdentifierString(rec["source"])); source != "" {
		item["publicationTitle"] = source
	}
	if volume := importIdentifierString(rec["volume"]); volume != "" {
		item["volume"] = volume
	}
	if issue := importIdentifierString(rec["issue"]); issue != "" {
		item["issue"] = issue
	}
	if pages := importIdentifierString(rec["pages"]); pages != "" {
		item["pages"] = pages
	}
	if doi := pubmedDOI(rec["articleids"]); doi != "" {
		item["DOI"] = doi
	}
	return item
}

// Register arXiv import as a reviewable Zotero item create.
func newImportArxivCmd(flags *rootFlags) *cobra.Command {
	var flagCollection string
	var flagFetchPDF bool

	cmd := &cobra.Command{
		Use:   "arxiv <id>",
		Short: "Import a preprint from arXiv metadata",
		Long: `Import a preprint from arXiv metadata.

The item previews by default and is created only under --yes; --dry-run always
wins over --yes.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if err := validateArxivIDArg(id); err != nil {
				return err
			}
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}
			item, err := fetchArxivItem(cmd, flags.timeout, id)
			if err != nil {
				return providerErr(err)
			}
			addImportCollection(item, flagCollection)

			return runSingleItemCreate(cmd, flags, singleItemCreate{
				operation: "import.arxiv",
				key:       id,
				source:    "arXiv (" + id + ")",
				item:      item,
				fetchPDF:  flagFetchPDF,
			})
		},
	}
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add the item to")
	cmd.Flags().BoolVar(&flagFetchPDF, "fetch-pdf", false, "Attach an open-access PDF via Zotero's desktop resolver (requires --via connector)")

	return cmd
}

// Fetch arXiv Atom XML and map the first matching entry to a Zotero preprint.
func fetchArxivItem(cmd *cobra.Command, timeout time.Duration, id string) (map[string]any, error) {
	if id == "" {
		return nil, fmt.Errorf("arXiv ID is required")
	}

	endpoint := importArxivBase + "/query?id_list=" + url.QueryEscape(id)
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("creating arXiv request: %w", err)
	}
	req.Header.Set("Accept", "application/atom+xml, application/xml;q=0.9, */*;q=0.8")
	req.Header.Set("User-Agent", "zotio/1.0.0")

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Timeout: timeout}, false).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching arXiv metadata: %w", err)
	}
	defer resp.Body.Close()

	body, err := readCappedExternalBody(resp.Body, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("reading arXiv response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, notFoundErr(fmt.Errorf("arXiv ID not found: %s", id))
	}
	// arXiv reports an unusable id as a feed entry, sometimes with HTTP 400, so
	// the body is read before the status decides.
	var feed arxivFeed
	parseErr := xml.Unmarshal(body, &feed)
	if parseErr == nil && len(feed.Entries) > 0 && strings.Contains(feed.Entries[0].ID, "/api/errors") {
		return nil, notFoundErr(fmt.Errorf("arXiv ID not found: %s (%s)", id, strings.Join(strings.Fields(feed.Entries[0].Summary), " ")))
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("arXiv request failed: HTTP %d", resp.StatusCode)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parsing arXiv response: %w", parseErr)
	}
	if len(feed.Entries) == 0 {
		return nil, notFoundErr(fmt.Errorf("arXiv ID not found: %s", id))
	}
	entry := feed.Entries[0]
	if _, returned, _ := strings.Cut(entry.ID, "/abs/"); arxivPaperID(returned) != arxivPaperID(id) {
		return nil, apiErr(fmt.Errorf("arXiv answered %s with entry %q; not importing another paper", id, entry.ID))
	}
	return arxivItemFromEntry(entry, id), nil
}

// arxivPaperID reduces an arXiv id to the paper it names: no version, and no
// subject class ("math.GT/0309136"), which arXiv drops from the ids it returns.
func arxivPaperID(id string) string {
	id = arxivVersionPattern.ReplaceAllString(strings.TrimSpace(id), "")
	if archive, number, ok := strings.Cut(id, "/"); ok {
		archive, _, _ = strings.Cut(archive, ".")
		return archive + "/" + number
	}
	return id
}

// Convert an arXiv Atom entry into a Zotero preprint map.
func arxivItemFromEntry(entry arxivEntry, id string) map[string]any {
	item := map[string]any{"itemType": "preprint"}
	if title := strings.Join(strings.Fields(entry.Title), " "); title != "" {
		item["title"] = title
	}
	if abstract := strings.TrimSpace(entry.Summary); abstract != "" {
		item["abstractNote"] = abstract
	}
	if creators := arxivCreators(entry.Authors); len(creators) > 0 {
		item["creators"] = creators
	}
	if date := arxivDate(entry.Published); date != "" {
		item["date"] = date
	}
	if archive, number, ok := strings.Cut(id, "/"); ok {
		// arXiv ids carry no subject class, and no reader of them allows one.
		archive, _, _ = strings.Cut(archive, ".")
		id = archive + "/" + number
	}
	if id != "" {
		item["archiveID"] = "arXiv:" + id
		item["repository"] = "arXiv"
		item["extra"] = "arXiv: " + id
	}
	if doi := strings.TrimSpace(entry.DOI); doi != "" {
		item["DOI"] = doi
	}
	return item
}

// Register ISBN import as a reviewable Zotero item create.
func newImportIsbnCmd(flags *rootFlags) *cobra.Command {
	var flagCollection string
	var flagFetchPDF bool

	cmd := &cobra.Command{
		Use:   "isbn <isbn>",
		Short: "Import a book from Open Library ISBN metadata",
		Long: `Import a book from Open Library ISBN metadata.

The item previews by default and is created only under --yes; --dry-run always
wins over --yes.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			isbn := args[0]
			if err := validateISBNArg(isbn); err != nil {
				return err
			}
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}
			item, err := fetchOpenLibraryItem(cmd, flags.timeout, isbn)
			if err != nil {
				return providerErr(err)
			}
			addImportCollection(item, flagCollection)

			return runSingleItemCreate(cmd, flags, singleItemCreate{
				operation: "import.isbn",
				key:       isbn,
				source:    "Open Library (" + isbn + ")",
				item:      item,
				fetchPDF:  flagFetchPDF,
			})
		},
	}
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add the item to")
	cmd.Flags().BoolVar(&flagFetchPDF, "fetch-pdf", false, "Attach an open-access PDF via Zotero's desktop resolver (requires --via connector)")

	return cmd
}

// Fetch Open Library ISBN JSON and map it to a Zotero book.
func fetchOpenLibraryItem(cmd *cobra.Command, timeout time.Duration, isbn string) (map[string]any, error) {
	if isbn == "" {
		return nil, fmt.Errorf("ISBN is required")
	}

	key := "ISBN:" + isbn
	endpoint := importOpenLibraryBase + "/api/books?format=json&jscmd=data&bibkeys=ISBN:" + url.QueryEscape(isbn)
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("creating Open Library request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "zotio/1.0.0")

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Timeout: timeout}, false).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching Open Library metadata: %w", err)
	}
	defer resp.Body.Close()

	body, err := readCappedExternalBody(resp.Body, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("reading Open Library response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, notFoundErr(fmt.Errorf("ISBN not found: %s", isbn))
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Open Library request failed: HTTP %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("parsing Open Library response: %w", err)
	}
	rec, ok := decoded[key].(map[string]any)
	if !ok || len(rec) == 0 {
		return nil, notFoundErr(fmt.Errorf("ISBN not found: %s", isbn))
	}
	return openLibraryItemFromData(rec, isbn), nil
}

// Convert an Open Library book record into a Zotero book map.
func openLibraryItemFromData(rec map[string]any, isbn string) map[string]any {
	item := map[string]any{"itemType": "book", "ISBN": isbn}
	if title := joinSubtitle(importIdentifierString(rec["title"]), importIdentifierString(rec["subtitle"])); title != "" {
		item["title"] = title
	}
	if creators := importIdentifierCreators(rec["authors"]); len(creators) > 0 {
		item["creators"] = creators
	}
	if publishDate := importIdentifierString(rec["publish_date"]); publishDate != "" {
		item["date"] = publishDate
	}
	if publisher := importIdentifierFirstName(rec["publishers"]); publisher != "" {
		item["publisher"] = publisher
	}
	if pages, ok := rec["number_of_pages"]; ok {
		item["numPages"] = pages
	}
	return item
}

// pubmedCreators maps eSummary authors. eSummary writes a person as "Surname
// Initials [Suffix]", which the general name parser would read backwards, and
// marks a group author with authtype CollectiveName.
func pubmedCreators(raw any) []map[string]any {
	entries, ok := raw.([]any)
	if !ok {
		return nil
	}
	creators := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		rec, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name := importIdentifierString(rec["name"])
		if name == "" {
			continue
		}
		last, initials, ok := splitPubmedName(name)
		if !ok || importIdentifierString(rec["authtype"]) == "CollectiveName" {
			last, initials = name, ""
		}
		creators = append(creators, importCreator("author", initials, last))
	}
	return creators
}

// splitPubmedName splits "Surname Initials [Suffix]". The suffix stays with the
// surname ("Smith, Jr."). A name without initials reports false.
func splitPubmedName(name string) (last, initials string, ok bool) {
	fields := strings.Fields(name)
	suffix := ""
	if n := len(fields); n > 2 && pubmedSuffixPattern.MatchString(fields[n-1]) && pubmedInitialsPattern.MatchString(fields[n-2]) {
		suffix = fields[n-1]
		if suffix == "Jr" || suffix == "Sr" {
			suffix += "."
		}
		fields = fields[:n-1]
	}
	n := len(fields)
	if n < 2 || !pubmedInitialsPattern.MatchString(fields[n-1]) {
		return "", "", false
	}
	last = strings.Join(fields[:n-1], " ")
	if suffix != "" {
		last += ", " + suffix
	}
	return last, fields[n-1], true
}

// Extract creator maps from identifier provider arrays without introducing a second name convention.
func importIdentifierCreators(raw any) []map[string]any {
	entries, ok := raw.([]any)
	if !ok {
		return nil
	}
	creators := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		rec, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if creator := parseCreatorName(importIdentifierString(rec["name"])); creator != nil {
			creators = append(creators, creator)
		}
	}
	return creators
}

// Extract DOI values from PubMed articleids arrays.
func pubmedDOI(raw any) string {
	entries, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, entry := range entries {
		rec, ok := entry.(map[string]any)
		if !ok || !strings.EqualFold(importIdentifierString(rec["idtype"]), "doi") {
			continue
		}
		if value := importIdentifierString(rec["value"]); value != "" {
			return value
		}
		if id := importIdentifierString(rec["id"]); id != "" {
			return id
		}
	}
	return ""
}

// Convert arXiv author elements through the existing Zotero creator parser.
func arxivCreators(authors []arxivAuthor) []map[string]any {
	creators := make([]map[string]any, 0, len(authors))
	for _, author := range authors {
		if creator := parseCreatorName(author.Name); creator != nil {
			creators = append(creators, creator)
		}
	}
	return creators
}

// Normalize arXiv timestamps to Zotero date strings.
func arxivDate(published string) string {
	published = strings.TrimSpace(published)
	if len(published) >= 10 {
		return published[:10]
	}
	return published
}

// Extract the first Open Library-style name value from provider arrays.
func importIdentifierFirstName(raw any) string {
	entries, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, entry := range entries {
		rec, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if name := importIdentifierString(rec["name"]); name != "" {
			return name
		}
	}
	return ""
}

// Read string fields from decoded provider JSON maps.
func importIdentifierString(raw any) string {
	value, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}
