// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

type crossRefWorkResponse struct {
	Message crossRefWork `json:"message"`
}

type crossRefWork struct {
	Title          []string            `json:"title"`
	Subtitle       []string            `json:"subtitle"`
	Author         []crossRefAuthor    `json:"author"`
	Editor         []crossRefAuthor    `json:"editor"`
	Published      crossRefDate        `json:"published"`
	DOI            string              `json:"DOI"`
	Type           string              `json:"type"`
	ContainerTitle []string            `json:"container-title"`
	Reference      []crossRefReference `json:"reference"`
	// Publisher backs the `book` arm of the citation-core check, whose
	// predicate requires a publisher that no other CrossRef field carries.
	Publisher string   `json:"publisher"`
	ISBN      []string `json:"ISBN"`
	// Volume, Issue and Page are the render-critical fields: a reference can be
	// fully identified and still print as "Author (2020). Title. Journal." with
	// no volume and no page range. CrossRef is the only honest oracle for them,
	// because an article-number journal legitimately has neither.
	Volume string `json:"volume"`
	Issue  string `json:"issue"`
	Page   string `json:"page"`
	// CrossRef abstract (JATS XML) for enrichment.
	Abstract string `json:"abstract"`
}

// fullTitle is the title with its subtitle, which CrossRef keeps apart.
func (w crossRefWork) fullTitle() string {
	return joinSubtitle(firstCrossRefString(w.Title, ""), firstCrossRefString(w.Subtitle, ""))
}

// titles are the forms an item may hold: each title (CrossRef lists
// translations beside the original) and the first one with its subtitle.
func (w crossRefWork) titles() []string {
	return append(slices.Clone(w.Title), w.fullTitle())
}

func joinSubtitle(title, subtitle string) string {
	title, subtitle = strings.TrimSpace(title), strings.TrimSpace(subtitle)
	if title == "" || subtitle == "" || strings.Contains(normalizeTitleForMatch(title), normalizeTitleForMatch(subtitle)) {
		return title
	}
	if strings.HasSuffix(title, "?") || strings.HasSuffix(title, "!") || strings.HasSuffix(title, ":") {
		return title + " " + subtitle
	}
	return title + ": " + subtitle
}

type crossRefReference struct {
	DOI string `json:"DOI"`
}

type crossRefAuthor struct {
	Family string `json:"family"`
	Given  string `json:"given"`
	// Name is set instead of the split parts for an organisation.
	Name  string `json:"name"`
	ORCID string `json:"ORCID"`
}

type crossRefDate struct {
	DateParts [][]int `json:"date-parts"`
}

// doiArgPattern matches a DOI after normalisation: the 10.<registrant>/<suffix>
// form every registration agency issues.
var doiArgPattern = regexp.MustCompile(`^10\.[0-9]+(\.[0-9]+)*/\S+$`)

// validateDOIArg rejects a value that is not a DOI, before any network call.
func validateDOIArg(value string) error {
	if !doiArgPattern.MatchString(normalizeDOI(value)) {
		return usageErr(fmt.Errorf("invalid DOI %q: expected the form 10.1234/suffix", value))
	}
	return nil
}

func newImportDoiCmd(flags *rootFlags) *cobra.Command {
	var flagCollection string
	var flagFetchPDF bool

	cmd := &cobra.Command{
		Use:   "doi <doi>",
		Short: "Import an item from DOI metadata (CrossRef, then DataCite)",
		Long: `Import an item from DOI metadata.

The DOI's registration agency is resolved automatically. CrossRef is asked
first; if it reports no such record, DataCite is asked. That covers registrants
CrossRef does not hold, including arXiv's own 10.48550/arXiv.* preprint DOIs,
Zenodo, Dryad, and figshare. A CrossRef outage is not treated as "no record",
so a transient failure is reported rather than being retried at a registry that
does not own the DOI.

The item previews by default and is created only under --yes; --dry-run always
wins over --yes.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The DOI import plan is known before fetching metadata: one create,
			// plus the resolver attachment when requested. In apply mode, reject
			// an over-cap plan before constructing clients or making network calls.
			if err := validateDOIArg(args[0]); err != nil {
				return err
			}
			doi := normalizeDOI(args[0])
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}
			if resolveMutationMode(flags).Apply {
				preflight := doiImportPreflightOps(doi, flagFetchPDF)
				if gateFailure := mutation.CheckGates(mutationOptions(flags), preflight); gateFailure != nil {
					env, runErr := runMutation(cmd.Context(), flags, "import.doi", preflight)
					return renderMutationResult(cmd, flags, env, runErr, nil)
				}
			}

			if err := refuseUnusableConnectorTarget(cmd.Context(), flags); err != nil {
				return err
			}

			item, err := fetchDOIItem(cmd, flags.timeout, doi)
			if err != nil {
				return providerErr(err)
			}
			addImportCollection(item, flagCollection)

			var res itemCreateResult
			var createErr error
			changes := []mutation.Change{
				{Field: "doi", Add: doi},
				{Field: "item", Add: item},
			}
			ops := []mutation.Op{{
				ID:        "import.doi",
				Key:       doi,
				Kind:      "item_create",
				Changes:   changes,
				Effective: func() []mutation.Change { return res.landedChanges(changes) },
				Apply: func() (string, any, error) {
					c, err := flags.newClient()
					if err != nil {
						return "failed", nil, err
					}
					if flagFetchPDF {
						res, err = routeResolverPDFCreate(cmd.Context(), flags, c, item, cmd.Flags().Changed("to"))
					} else {
						res, err = routeCreateItem(cmd.Context(), flags, c, item, itemCreateSourceURI(item), cmd.Flags().Changed("to"))
					}
					createErr = err
					return singleItemCreateApplyResult(res, err, doi)
				},
			}}
			if flagFetchPDF {
				ops = append(ops, mutation.Op{
					ID:   "import.doi:resolver-pdf",
					Key:  doi,
					Kind: "attachment_create",
					Changes: []mutation.Change{{
						Field: "attachment",
						Add: map[string]any{
							"source":    "resolver",
							"condition": "when an open-access PDF resolver is available",
						},
					}},
					Apply: func() (string, any, error) {
						outcome, err := attachResolverPDF(cmd.Context(), flags, &res)
						return resolverPDFApplyResult(res, outcome, err)
					},
				})
			}
			env, runErr := runMutation(cmd.Context(), flags, "import.doi", ops)
			if errors.Is(createErr, errTrashedTarget) {
				runErr = preferApplyErr(runErr, createErr)
			}
			if res.Via == "connector" && (runErr == nil || createNeedsMirrorRefresh(env)) {
				refreshItemsFromLocalAPI(cmd.Context(), flags)
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add the item to")
	cmd.Flags().BoolVar(&flagFetchPDF, "fetch-pdf", false, "Attach an open-access PDF via Zotero's desktop resolver (requires --via connector)")

	return cmd
}

// doiImportPreflightOps describes the countable writes before CrossRef metadata
// is available. The fully detailed operations are still built and run later.
func doiImportPreflightOps(doi string, fetchPDF bool) []mutation.Op {
	ops := []mutation.Op{{
		ID:      "import.doi",
		Key:     doi,
		Kind:    "item_create",
		Changes: []mutation.Change{{Field: "doi"}},
	}}
	if fetchPDF {
		ops = append(ops, mutation.Op{
			ID:      "import.doi:resolver-pdf",
			Key:     doi,
			Kind:    "attachment_create",
			Changes: []mutation.Change{{Field: "attachment"}},
		})
	}
	return ops
}

// fetchDOIItem resolves a DOI to a Zotero item without assuming which registry
// owns it. See import_datacite.go for why this is a fallback and not a prefix
// table.
func fetchDOIItem(cmd *cobra.Command, timeout time.Duration, doi string) (map[string]any, error) {
	return fetchDOIItemWithCache(cmd.Context(), &http.Client{Timeout: timeout}, doi, nil)
}

// fetchDOIItemWithCache tries CrossRef, then DataCite. Only a "no such record"
// answer from CrossRef triggers the fallback: a timeout, a transport failure or
// a 5xx means CrossRef may well own the DOI and is simply unavailable, so
// retrying the same question at a registry that definitely does not own it
// would trade a truthful transient error for a misleading permanent one.
//
// When both miss, the error names both attempts. The single-registry message
// ("fetching CrossRef metadata: HTTP 404") is what sent a downstream consumer
// hunting for a malformed DOI when the DOI was fine and the registry was wrong.
func fetchDOIItemWithCache(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) (map[string]any, error) {
	work, crossRefErr := fetchCrossRefWork(ctx, httpClient, doi, providerCache)
	if crossRefErr == nil {
		return crossRefItemFromWork(work, doi), nil
	}
	if !isRegistryRecordAbsent(crossRefErr) {
		return nil, crossRefErr
	}

	attrs, dataCiteErr := fetchDataCiteAttributes(ctx, httpClient, doi, providerCache)
	if dataCiteErr == nil {
		return dataCiteItemFromAttributes(attrs, doi), nil
	}
	// crossRefErr already self-identifies ("fetching CrossRef metadata: ..."),
	// so naming CrossRef again here would stutter.
	if isRegistryRecordAbsent(dataCiteErr) {
		return nil, notFoundErr(fmt.Errorf("resolving DOI metadata: %w; DataCite: %w", crossRefErr, dataCiteErr))
	}
	return nil, fmt.Errorf("resolving DOI metadata: %w; DataCite: %w", crossRefErr, dataCiteErr)
}

// isRegistryRecordAbsent reports whether an error means "this registry has no
// such DOI" rather than "this registry could not answer". It reads the typed
// status of an httpStatusError, never the message text: the message carries an
// untrusted provider body, so a 500 whose body mentions "HTTP 404" must not
// read as an absent record. 404 and 410 are the two ways a DOI registry says
// it has no record.
func isRegistryRecordAbsent(err error) bool {
	var status *httpStatusError
	return errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusGone)
}

func fetchCrossRefWork(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) (crossRefWork, error) {
	if doi == "" {
		return crossRefWork{}, fmt.Errorf("DOI is required")
	}
	var decoded crossRefWorkResponse
	rawURL := enrichCrossRefBase + "/works/" + url.PathEscape(doi)
	if err := getCappedProviderJSON(ctx, httpClient, providerCrossRef, rawURL, providerCache, &decoded); err != nil {
		return crossRefWork{}, fmt.Errorf("fetching CrossRef metadata: %w", err)
	}
	return decoded.Message, nil
}

func fetchCrossRefReferenceDOIs(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) ([]string, error) {
	work, err := fetchCrossRefWork(ctx, httpClient, doi, providerCache)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(work.Reference))
	for _, ref := range work.Reference {
		if ref.DOI != "" {
			refs = append(refs, ref.DOI)
		}
	}
	return refs, nil
}

func crossRefItemFromWork(work crossRefWork, fallbackDOI string) map[string]any {
	item := map[string]any{
		"itemType": crossRefItemType(work.Type),
		"title":    cmp.Or(work.fullTitle(), fallbackDOI),
	}
	creators := crossRefCreators(work.Author)
	switch item["itemType"] {
	case "book", "bookSection", "conferencePaper":
		for _, editor := range crossRefCreators(work.Editor) {
			editor["creatorType"] = "editor"
			creators = append(creators, editor)
		}
	}
	if len(creators) > 0 {
		item["creators"] = creators
	}
	if year := crossRefYear(work.Published); year != "" {
		item["date"] = year
	}
	if work.DOI != "" {
		item["DOI"] = work.DOI
	} else {
		item["DOI"] = fallbackDOI
	}
	switch item["itemType"] {
	case "bookSection", "conferencePaper":
		volume, series := crossRefVolumeTitle(work.ContainerTitle)
		if volume != "" {
			setCrossRefContainerTitle(item, volume)
		}
		if series != "" {
			item["series"] = series
		}
	default:
		if containerTitle := firstCrossRefString(work.ContainerTitle, ""); containerTitle != "" {
			setCrossRefContainerTitle(item, containerTitle)
		}
	}
	switch item["itemType"] {
	case "book", "bookSection", "conferencePaper":
		setImportField(item, "publisher", html.UnescapeString(work.Publisher))
		setImportField(item, "ISBN", strings.Join(work.ISBN, " "))
	case "thesis", "report", "dataset":
		setImportField(item, "publisher", html.UnescapeString(work.Publisher))
	}
	// Include the abstract (CrossRef returns JATS XML).
	if abstract := stripJATS(work.Abstract); abstract != "" {
		item["abstractNote"] = abstract
	}
	// CrossRef volume, issue, and page are render-critical fields, and the
	// work struct already carries them: emit what the Zotero item type
	// defines so citations print completely. A record can still lack them
	// (article-number journals legitimately have neither volume nor pages),
	// in which case the caller backfills from page metadata where it can.
	setCrossRefVolumeIssuePages(item, work)
	return item
}

// itemTypeCitationFields reports which of volume, issue and pages the Zotero
// schema defines for an item type, so no importer writes a field the type
// rejects (a Web API create fails on an undefined field). Checked against
// the global schema.json shipped in Zotero 7 (itemTypes[].fields):
// journalArticle, magazineArticle, newspaperArticle and conferencePaper take
// all three; bookSection takes volume and pages; book takes volume (its page
// count is numPages, not pages); report and patent take pages; thesis,
// preprint, document and webpage take none.
func itemTypeCitationFields(itemType string) (volume, issue, pages bool) {
	switch itemType {
	case "journalArticle", "magazineArticle", "newspaperArticle", "conferencePaper":
		return true, true, true
	case "bookSection":
		return true, false, true
	case "book":
		return true, false, false
	case "report", "patent":
		return false, false, true
	default:
		return false, false, false
	}
}

// setCrossRefVolumeIssuePages emits the CrossRef volume, issue, and page
// only onto fields the resolved item type defines.
func setCrossRefVolumeIssuePages(item map[string]any, work crossRefWork) {
	itemType, _ := item["itemType"].(string)
	wantVolume, wantIssue, wantPages := itemTypeCitationFields(itemType)
	if wantVolume && strings.TrimSpace(work.Volume) != "" {
		item["volume"] = strings.TrimSpace(work.Volume)
	}
	if wantIssue && strings.TrimSpace(work.Issue) != "" {
		item["issue"] = strings.TrimSpace(work.Issue)
	}
	if wantPages && strings.TrimSpace(work.Page) != "" {
		item["pages"] = strings.TrimSpace(work.Page)
	}
}

// crossRefVolumeTitle splits the containers of a chapter or a proceedings paper.
// A volume in a book series is deposited as series, then volume: "Lecture Notes
// in Computer Science", "Computer Vision - ECCV 2014".
func crossRefVolumeTitle(titles []string) (volume, series string) {
	volume = firstCrossRefString(titles, "")
	for _, title := range titles {
		if next := firstCrossRefString([]string{title}, ""); next != "" && next != volume {
			series, volume = volume, next
		}
	}
	return volume, series
}

// setCrossRefContainerTitle places CrossRef's container title in the field
// supported by the resolved Zotero item type. A CrossRef container is not
// necessarily a thesis university, so thesis items deliberately omit it.
// Types without a matching container field retain it in Extra rather than
// making the import invalid.
func setCrossRefContainerTitle(item map[string]any, containerTitle string) {
	itemType, _ := item["itemType"].(string)
	switch itemType {
	case "journalArticle", "magazineArticle", "newspaperArticle":
		item["publicationTitle"] = containerTitle
	case "conferencePaper":
		item["proceedingsTitle"] = containerTitle
	case "bookSection":
		item["bookTitle"] = containerTitle
	case "thesis":
		// CrossRef's container title does not establish a university.
	default:
		item["extra"] = "Container: " + containerTitle
	}
}

func crossRefItemType(crossRefType string) string {
	switch crossRefType {
	case "journal-article":
		return "journalArticle"
	case "proceedings-article":
		return "conferencePaper"
	case "book-chapter":
		return "bookSection"
	case "dissertation":
		return "thesis"
	case "report":
		return "report"
	case "posted-content":
		return "preprint"
	case "book", "edited-book", "monograph", "reference-book":
		return "book"
	default:
		return "document"
	}
}

func crossRefCreators(authors []crossRefAuthor) []map[string]any {
	creators := make([]map[string]any, 0, len(authors))
	for _, author := range authors {
		creator := importCreator("author", author.Given, author.Family)
		if creator == nil {
			creator = importCreator("author", "", author.Name)
		}
		if creator != nil {
			creators = append(creators, creator)
		}
	}
	return creators
}

func crossRefYear(published crossRefDate) string {
	// CrossRef writes an unknown date as [[null]], which decodes to year 0.
	if len(published.DateParts) == 0 || len(published.DateParts[0]) == 0 || published.DateParts[0][0] <= 0 {
		return ""
	}
	return fmt.Sprintf("%d", published.DateParts[0][0])
}

// crossRefForeignMarkupRE matches the MathML, JATS and small-caps tags of a
// CrossRef title. Zotero shows <i>, <b>, <sub> and <sup>, so those stay.
var crossRefForeignMarkupRE = regexp.MustCompile(`(?i)</?(?:(?:mml|jats):[a-z-]+|math|scp)(?:\s[^<>]*)?/?>`)

// firstCrossRefString returns the first non-empty value as plain text: CrossRef
// serves deposited XML entities ("Astronomy &amp; Astrophysics") and line
// breaks unchanged.
func firstCrossRefString(values []string, fallback string) string {
	for _, value := range values {
		value = crossRefForeignMarkupRE.ReplaceAllString(html.UnescapeString(value), "")
		if value = strings.Join(strings.Fields(value), " "); value != "" {
			return value
		}
	}
	return fallback
}
