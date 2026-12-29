// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Metadata enrichment/remediation pipeline. Turns the
// read-only `items audit` work queues (missing DOI / abstract / PDF) into
// provider-backed fixes: resolve metadata from CrossRef (DOI, abstract) and
// Unpaywall (open-access PDF attachments), build a proposed patch plan, preview it by
// default, and apply via the existing PATCH/POST paths when --yes is set.
// Where each value came from is recorded in the run journal; --provenance
// extra also appends a provenance line to the item's Extra field.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/mutation"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// Overridable provider base URLs (tests point them at httptest servers).
var (
	enrichCrossRefBase  = "https://api.crossref.org"
	enrichUnpaywallBase = "https://api.unpaywall.org/v2"
	enrichOpenAlexBase  = "https://api.openalex.org"
	// Provider seams for Semantic Scholar DOI/abstract fallbacks and OpenCitations DOI validation.
	enrichSemanticScholarBase = "https://api.semanticscholar.org/graph/v1"
	enrichOpenCitationsBase   = openCitationsIndexBase
)

// openCitationsIndexBase is the OpenCitations Index API v1. Its old address
// (opencitations.net/index/api/v1, and the COCI path before it) now answers
// with a cross-origin redirect, which zotio refuses. The same API serves
// /references, /citations, /citation-count and /metadata.
const openCitationsIndexBase = "https://api.opencitations.net/index/v1"

const maxEnrichProviderResponseBytes = 4 << 20
const maxEnrichPDFBytes int64 = 100 << 20

var enrichPDFURLSafetyCheck = rejectLocalPDFURL
var enrichPDFDownloaderFactory = newEnrichPDFDownloader

var jatsTagRE = regexp.MustCompile(`<[^>]+>`)

type enrichAction string

const (
	enrichActionPatch  enrichAction = "patch"
	enrichActionAttach enrichAction = "attach"
	// enrichActionTag writes tags, which a field PATCH cannot do safely: the
	// tag array is replace-only, so the write has to re-read the item's
	// current tags and merge. It therefore reuses the tag-write applier
	// instead of the field-patch path.
	enrichActionTag enrichAction = "tag"
	// enrichActionStripProvenance removes zotio's provenance lines from Extra.
	enrichActionStripProvenance enrichAction = "strip_provenance"
)

// enrichProposal is one proposed remediation for one item.
type enrichProposal struct {
	Key         string         `json:"key"`
	Title       string         `json:"title"`
	Category    string         `json:"category"`
	Action      enrichAction   `json:"action"`
	Source      string         `json:"source"`
	Note        string         `json:"note"`
	Fields      map[string]any `json:"fields,omitempty"`      // fields: field -> new value
	Attachment  map[string]any `json:"attachment,omitempty"`  // linked_url attach: child item body
	AttachMode  string         `json:"attach_mode,omitempty"` // missing-pdf: linked-url or linked-file
	DownloadURL string         `json:"download_url,omitempty"`
	PDFPath     string         `json:"pdf_path,omitempty"`
	Tags        []string       `json:"tags,omitempty"` // subject enrichment: namespaced tags to add
	// Statuses now live in mutation.Result items, not proposal JSON.
	version any               // item version for the PATCH conflict guard (not serialized)
	extra   string            // item's current Extra so provenance appends instead of replacing (not serialized)
	revert  []mutation.Change // inverse Apply captured from the live item, for journal undo (not serialized)
	// identity is what the lookup identified the work by, in the mirror's copy
	// of the item (not serialized). See enrichIdentityConflict.
	identity enrichIdentity
	// provenanceExtra appends the provenance line to Extra (--provenance
	// extra); by default the journal alone records the provenance.
	provenanceExtra bool
	// effective is what a strip write removed from the live Extra, for the
	// journal and the mirror (nil for every other action).
	effective []mutation.Change
}

// enrichIdentity is the DOI, PMID or title a lookup searched for.
type enrichIdentity struct{ doi, pmid, title string }

func enrichItemDOI(data map[string]any) string {
	return strings.ToLower(cmp.Or(normalizeDOI(stringFromMap(data, "DOI")), extraDOI(stringFromMap(data, "extra"))))
}

func newEnrichIdentity(category string, data map[string]any) enrichIdentity {
	switch category {
	case enrichCategoryStripProvenance:
		return enrichIdentity{} // asks no provider
	case "missing_doi":
		return enrichIdentity{title: enrichTitleKey(stringFromMap(data, "title"), enrichMatchGuarded)}
	case "missing_mesh":
		// PubMed is asked by PMID, and by DOI only without one.
		if pmid := pubmedIDFromItem(data); pmid != "" {
			return enrichIdentity{pmid: pmid}
		}
	}
	return enrichIdentity{doi: enrichItemDOI(data)}
}

// enrichIdentityConflict reports a live item that no longer names the work the
// lookup answered for: someone corrected its DOI, PMID or title since the last
// sync, and the proposal holds the metadata of the other work.
func enrichIdentityConflict(flags *rootFlags, p *enrichProposal, liveData map[string]any) map[string]any {
	for _, field := range []struct{ name, planned, live string }{
		{"DOI", p.identity.doi, enrichItemDOI(liveData)},
		{"PMID", p.identity.pmid, pubmedIDFromItem(liveData)},
		{"title", p.identity.title, enrichTitleKey(stringFromMap(liveData, "title"), enrichMatchGuarded)},
	} {
		if field.planned != "" && field.planned != field.live {
			return map[string]any{
				"code":    "identity_changed",
				"message": fmt.Sprintf("the live item has another %s than the synced copy this metadata was looked up for; nothing written, run '%s' and try again", field.name, libraryScopedCommand(flags, "zotio sync")),
			}
		}
	}
	return nil
}

type enrichLocalReadError struct {
	err error
}

func (e *enrichLocalReadError) Error() string {
	return fmt.Sprintf("loading item from local store: %v", e.err)
}

func (e *enrichLocalReadError) Unwrap() error {
	return e.err
}

func newItemsEnrichCmd(flags *rootFlags) *cobra.Command {
	var (
		flagMissingDOI        bool
		flagMissingAbstract   bool
		flagMissingPDF        bool
		flagRepairPDF         bool
		flagMissingCitation   bool
		flagMissingSubjects   bool
		flagMissingMesh       bool
		flagLimit             int
		flagEmail             string
		flagNoOpenAlex        bool
		flagNoSemanticScholar bool
		flagValidate          bool
		flagCollection        string
		flagScope             string
		flagAttachMode        string
		flagPDFDir            string
		flagMatch             string
		flagRefresh           bool
		flagProviders         string
		flagProvenance        string
		flagStripProvenance   bool
		flagBatch             bool
		// Exact remediation from `library health`
		// feeds item keys to enrichment so it previews/applies only the findings
		// it recommended, instead of broadening back out to the whole queue.
		keysFrom string
		keys     string
	)

	cmd := &cobra.Command{
		Use:   "enrich",
		Short: "Fill or validate item metadata (DOI, abstract, open-access PDF attachment) from CrossRef, OpenAlex, Semantic Scholar, Unpaywall, and OpenCitations",
		// --agent no longer implies --yes; help names --yes as the apply switch. --scope selects the enrichment cohort.
		Long: `Resolve missing metadata for locally synced items and apply it back to Zotero.

Work queues come from the same checks as 'items audit':
  --missing-doi       resolve a DOI by title from CrossRef, then OpenAlex/Semantic Scholar
                      (exact title plus the match checks below; see --match)
  --missing-abstract  fill the abstract from CrossRef, then OpenAlex/Semantic Scholar (requires the item's DOI)
  --missing-pdf       attach an open-access PDF from Unpaywall (requires DOI)
  --repair-pdf        re-attach an open-access PDF for items whose EXISTING attachment
                      file is missing or broken on disk (requires DOI and an exact key
                      set from --keys/--keys-from, since "broken" is a live fact this
                      command cannot observe locally). Feed it the broken_attachment_file
                      findings from 'zotio library health --verify-files --json'.
  --missing-citation  fill the core citation fields from CrossRef (requires DOI):
                      creators, title, date and the venue field of the item's
                      own type, plus volume/issue/pages when CrossRef carries
                      them and the item's copy is blank. A blank volume is only
                      a defect if the venue actually has one, so those fields
                      are reported by --validate, not by 'library health'.
  --missing-subjects  propose OpenAlex subject terms as automatic "concept/<term>"
                      tags for untagged items (requires DOI). Only concepts
                      OpenAlex scores at or above 0.50 are proposed, the
                      strongest six at most, so an untagged library becomes
                      facetable without burying the operator's own tags.
  --missing-mesh      propose PubMed MeSH descriptors as automatic "mesh/<descriptor>"
                      tags for items with a PMID (the PMID field or an Extra
                      "PMID:" line) or a DOI that PubMed knows. The PMID is read
                      from the item; a DOI is resolved through PubMed ESearch.
                      Every MeshHeadingList descriptor is proposed in PubMed's
                      order; qualifiers and the major-topic marker are not.
                      Items that already carry a mesh/ tag are left alone, and
                      a term the item already has is never proposed twice. A
                      record PubMed has not indexed yet is skipped, so a later
                      run picks it up. PubMed calls send tool=zotio and the
                      --email contact, paced to 3 requests per second with the
                      same retry, budget and cache as the other providers.

PDF attachment modes:
  linked-url   create a linked_url attachment (default; no download)
  linked-file  download the PDF to --pdf-dir and create a linked_file child item; linked files do not sync to other devices

Downloaded PDFs accept application/pdf, application/octet-stream, or an absent
Content-Type, then must pass a %PDF- magic check. Stored (imported-file)
retro-attachment is handled by 'zotio attachments add <item-key> <file>', which
uploads through the Zotero Web API file-upload protocol.

By default this previews the proposed changes (a patch plan) and never downloads
PDF bytes. Pass --scope to select the cohort through the shared grammar
(collection:KEY, tag:NAME, item:KEY, query:TEXT, saved-search:KEY); --collection
is the older spelling of --scope collection:KEY and still works. Pass
--keys/--keys-from to scope to exact item keys. Pass --yes to apply via the
Zotero API; --dry-run always previews.

Provenance: the run journal records, for each applied item, the fields written,
the provider and the date ('zotio journal show <run-id>'). By default (--provenance
none) nothing is added to the item itself: Zotero exports an Extra line it does
not recognise as the note field of BibTeX, BibLaTeX and CSL JSON, so a
provenance line in Extra ends up in reference lists. --provenance extra also
appends "zotio: <fields> added via <provider> on <date>" to Extra, as older
versions did. --strip-provenance removes those lines (and only those) from the
items in scope without asking any provider; preview first, apply with --yes,
undo with 'zotio journal undo'.

DOI match rule (--missing-doi):
  --match guarded  (default) a candidate must have the item's exact title
                   (word boundaries kept: "Re-sign" is not "Resign") AND agree
                   with the item wherever both sides carry the data: the first
                   creator's complete family name (accents, hyphens and
                   particles such as "van" ignored), the year (within one), and
                   the work type (preprint with a posted preprint,
                   journalArticle with journal-article, conferencePaper with
                   proceedings-article or book-chapter, book, bookSection with
                   book-chapter, thesis with dissertation, report, dataset). A
                   preprint takes a DOI only when the candidate is shown to be
                   a preprint (its type, or a preprint server's DOI prefix such
                   as arXiv's 10.48550 or bioRxiv's 10.1101). A candidate that
                   fails a check is reported as guarded, with its DOI and the
                   reason, and is never applied, not even when a later provider
                   returns the same DOI. Several passing candidates with
                   different DOIs are reported as ambiguous unless a later
                   provider confirms one of them on every check.
  --match title    exact title only, the older rule.

Providers, partial results and the lookup cache:
  Each provider host is paced for the whole run. CrossRef starts at 1 request
  per second, then at half the rate it advertises (kept between 0.2 and 50
  per second) with at most as many requests in flight as its
  X-Concurrency-Limit; OpenAlex and Unpaywall at 5 per second; Semantic
  Scholar at 1 per second; OpenCitations and PubMed at 3. Every 429 or 503
  halves a provider's pace for the rest of the run (down to 1/16), and a
  streak of answers speeds it up again step by step. A 429 or 503 is retried
  up to 3 times, after the provider's Retry-After or an exponential backoff.
  A provider that would make the run wait more than one minute in total
  beyond its normal pace (slowdowns, Retry-After, backoff) is skipped for the
  rest of the run, at once when one Retry-After alone asks for longer; each
  skipped provider is named once on stderr.

  API keys, read from the environment and sent as headers only:
    OPENALEX_API_KEY          OpenAlex, as Authorization: Bearer. Without it
                              requests draw on a free daily budget shared by
                              everyone on your network address; when that is
                              spent, OpenAlex is skipped and the warning says
                              when the budget resets.
    SEMANTIC_SCHOLAR_API_KEY  Semantic Scholar, as x-api-key. Without it
                              Semantic Scholar is best effort: one attempt
                              per lookup, no retry waits, and skipped after
                              3 refusals (HTTP 429) in a row.
  Errors never quote request URLs or headers, so the --email contact and the
  keys stay out of the output.

  --providers limits a run to the named providers, for example
  --providers crossref; naming a provider the selected modes do not use, or
  leaving a mode with none, is a usage error.

  A provider failure for one item never discards the others. The plan lists
  every item that resolved; journal.outcomes classes every queued item as
  resolved, not_found (every consulted provider answered, none had it),
  incomplete (some answered without a match, others could not be consulted:
  answered_by and not_consulted name them), lookup_failed (no provider
  answered; names the provider and status), guarded, ambiguous, or skipped
  (nothing to look up), and journal.providers counts requests, retries, 429s
  and cache hits per provider. Exit codes:
    0   no item is incomplete or failed
    13  some items are incomplete or failed and at least one item was
        answered; with --yes the resolved items are still applied, each on
        its own
    7   no item was answered and every failure was a rate limit
    4   no item was answered and a provider refused authorisation (401/403)
    2   no item was answered and a provider rejected the request (other 4xx)
    5   no item was answered for any other provider failure
  When the apply itself fails (a conflict, a refused gate, a missing write
  key), its own exit code stands and the lookup problems are listed beside it.

  Provider answers, found and not found, are cached under the zotio data
  directory (enrich-cache), keyed by the query sent. An answer that carries
  what the mode can use (a match, an abstract, a missing citation field,
  subject terms, an open-access link the attach mode accepts) is kept 30
  days; an answer without it, 7 days. Errors and 429s are never cached. A
  plain preview (no --yes) fills the cache, so the apply run that follows
  asks nothing new; an explicit --dry-run reads the cache but writes
  nothing. --refresh asks every provider again and still saves the answers;
  the global --no-cache neither reads nor writes the lookup cache.`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			attachMode := strings.TrimSpace(flagAttachMode)
			switch attachMode {
			case "linked-url", "linked-file":
			case "stored":
				return usageErr(fmt.Errorf("--attach-mode stored is not supported by items enrich; retro-attach a stored file with `zotio attachments add <item-key> <file>` (or use linked-url/linked-file here)"))
			default:
				return usageErr(fmt.Errorf("--attach-mode must be one of linked-url, linked-file"))
			}
			// --repair-pdf shares every part of the missing-pdf attach path
			// except its work queue, so the attachment flags gate on both.
			wantsPDF := flagMissingPDF || flagRepairPDF
			if cmd.Flags().Changed("attach-mode") && !wantsPDF {
				return usageErr(fmt.Errorf("--attach-mode is only valid with --missing-pdf or --repair-pdf"))
			}
			if cmd.Flags().Changed("pdf-dir") && !wantsPDF {
				return usageErr(fmt.Errorf("--pdf-dir is only valid with --missing-pdf or --repair-pdf"))
			}
			if wantsPDF && attachMode == "linked-file" && strings.TrimSpace(flagPDFDir) == "" {
				return usageErr(fmt.Errorf("--pdf-dir is required with --attach-mode linked-file"))
			}
			if wantsPDF && attachMode == "linked-file" {
				if err := refuseGroupLinkedFile(flags); err != nil {
					return err
				}
			}
			if flagStripProvenance && (flagValidate || flagMissingDOI || flagMissingAbstract || wantsPDF || flagMissingCitation || flagMissingSubjects || flagMissingMesh) {
				return usageErr(fmt.Errorf("--strip-provenance runs on its own: it cannot be combined with a --missing-* mode, --repair-pdf or --validate"))
			}
			if flagValidate && (flagMissingDOI || flagMissingAbstract || wantsPDF || flagMissingCitation || flagMissingSubjects || flagMissingMesh) {
				return usageErr(fmt.Errorf("--validate only reports: it cannot be combined with a --missing-* mode or --repair-pdf"))
			}
			if !flagStripProvenance && !flagValidate && !flagMissingDOI && !flagMissingAbstract && !wantsPDF && !flagMissingCitation && !flagMissingSubjects && !flagMissingMesh {
				return usageErr(fmt.Errorf("specify at least one of --missing-doi, --missing-abstract, --missing-pdf, --repair-pdf, --missing-citation, --missing-subjects, --missing-mesh, --validate, or --strip-provenance"))
			}
			if flagBatch {
				if err := enrichBatchFlagsErr(cmd, flags); err != nil {
					return err
				}
			}
			switch flagProvenance {
			case enrichProvenanceModeNone, enrichProvenanceModeExtra:
			default:
				return usageErr(fmt.Errorf("--provenance must be one of %s, %s", enrichProvenanceModeNone, enrichProvenanceModeExtra))
			}
			if err := refuseEmptySelectors(cmd, "keys", "keys-from", "scope", "collection"); err != nil {
				return err
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			matchRule := strings.TrimSpace(flagMatch)
			switch matchRule {
			case enrichMatchGuarded, enrichMatchTitle:
			default:
				return usageErr(fmt.Errorf("--match must be one of %s, %s", enrichMatchGuarded, enrichMatchTitle))
			}
			if cmd.Flags().Changed("match") && !flagMissingDOI {
				return usageErr(fmt.Errorf("--match is only valid with --missing-doi"))
			}
			if flagRefresh && flagValidate {
				return usageErr(fmt.Errorf("--refresh has no effect with --validate: validation always asks the providers"))
			}
			// --validate runs on its own, so it alone decides which
			// providers the run consults.
			modes := enrichModes{
				doi: flagMissingDOI, abstract: flagMissingAbstract, pdf: wantsPDF, citation: flagMissingCitation,
				subjects: flagMissingSubjects, mesh: flagMissingMesh,
			}
			if flagValidate {
				modes = enrichModes{validate: true}
			}
			providerFilter, err := enrichProviderSelection(flagProviders, modes, map[string]bool{
				providerOpenAlex: flagNoOpenAlex, providerSemanticScholar: flagNoSemanticScholar,
			})
			if err != nil {
				return err
			}
			// Whether an attachment file is broken is only knowable from the
			// live desktop API, which this command does not call. Without a
			// bounded cohort the queue would be "every item that HAS a PDF",
			// and applying that would attach a second copy to a healthy
			// library. Fail closed instead of guessing the cohort.
			//
			// --collection counts: it is the older spelling of
			// --scope collection:KEY (collectionScopeExpr lowers it below),
			// and it names just as bounded a cohort. Checking only the raw
			// --scope string here would reject the documented spelling.
			if flagRepairPDF && strings.TrimSpace(keys) == "" && strings.TrimSpace(keysFrom) == "" &&
				strings.TrimSpace(flagScope) == "" && strings.TrimSpace(flagCollection) == "" {
				return usageErr(fmt.Errorf("--repair-pdf requires --keys, --keys-from, --scope, or --collection: a broken attachment file is a live fact this command cannot detect, so it repairs only the items you name (pipe `zotio library health --verify-files --json` findings in)"))
			}
			if wantsPDF && strings.TrimSpace(flagEmail) == "" && enrichUnpaywallEmail() == "" {
				return usageErr(fmt.Errorf("--missing-pdf/--repair-pdf requires a contact email: pass --email you@example.org or set UNPAYWALL_EMAIL"))
			}

			pdfDir := ""
			if wantsPDF && attachMode == "linked-file" {
				abs, err := filepath.Abs(flagPDFDir)
				if err != nil {
					return usageErr(fmt.Errorf("resolving --pdf-dir: %w", err))
				}
				pdfDir = abs
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			if rawDB == nil {
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			if strings.TrimSpace(keys) != "" && strings.TrimSpace(keysFrom) != "" {
				return usageErr(fmt.Errorf("--keys cannot be combined with --keys-from"))
			}
			// --scope and --keys/--keys-from both hand the work queue an exact key
			// set, and the grammar has no multi-key arm to reconcile them through,
			// so there is no expression that could prove they agree.
			if strings.TrimSpace(flagScope) != "" && (strings.TrimSpace(keys) != "" || strings.TrimSpace(keysFrom) != "") {
				return usageErr(fmt.Errorf("--scope cannot be combined with --keys/--keys-from: both select exact item keys and the scope grammar has no multi-key arm to reconcile them; pass one of them"))
			}
			// --collection lowers to an exact scope key set below, so combining it
			// with an explicit key set has the same ambiguity as --scope.
			if strings.TrimSpace(flagCollection) != "" && (strings.TrimSpace(keys) != "" || strings.TrimSpace(keysFrom) != "") {
				return usageErr(fmt.Errorf("--collection cannot be combined with --keys/--keys-from: both select exact item keys; pass one of them"))
			}
			// Lowered to a scope also because repair_pdf, whose queue has no safe
			// library-wide form, needs the collection as an exact key allow-set.
			effectiveScope, err := collectionScopeExpr(flagScope, flagCollection)
			if err != nil {
				return err
			}
			if strings.TrimSpace(flagCollection) != "" {
				if err := validateKeyArg("collection", strings.TrimSpace(flagCollection)); err != nil {
					return err
				}
			}
			sel, err := resolveScopeSelection(cmd, flags, "items enrich", db, effectiveScope)
			if err != nil {
				return err
			}
			keysInput := cmd.InOrStdin()
			var repairFilter map[string]bool
			if flagRepairPDF && keys == "" && keysFrom != "" {
				// The repair queue takes any item it is given, so a health
				// report must name only the ones to repair.
				data, err := readKeysInput(commandContext(cmd), keysFrom, keysInput)
				if err != nil {
					if commandContext(cmd).Err() != nil {
						return err
					}
					return usageErr(err)
				}
				repairs, err := repairPDFFindings(data)
				if err != nil {
					return err
				}
				if repairFilter, err = enrichKeyFilter(commandContext(cmd), "", "-", bytes.NewReader(repairs)); err != nil {
					return err
				}
				keysFrom, keysInput = "-", bytes.NewReader(data)
			}
			keyFilter, err := enrichKeyFilter(commandContext(cmd), keys, keysFrom, keysInput)
			if err != nil {
				return err
			}
			// A resolved cohort enters the same allow-set --keys-from feeds, so the
			// two spellings share one selection path instead of two.
			if sel.restricted() {
				keyFilter = sel.Keys
			}
			// The default keeps a run over the whole library small. A cohort
			// that the caller named is taken whole.
			if !cmd.Flags().Changed("limit") && (keyFilter != nil || sel.restricted() || strings.TrimSpace(flagCollection) != "") {
				flagLimit = 0
			}

			httpClient := &http.Client{Timeout: enrichTimeout(flags.timeout)}
			useOpenAlex := !flagNoOpenAlex
			useSemanticScholar := !flagNoSemanticScholar
			contactEmail := strings.TrimSpace(flagEmail)
			if contactEmail == "" {
				contactEmail = enrichUnpaywallEmail()
			}
			if flagValidate {
				// Validation compares stored metadata with what the providers
				// say now, so it is paced but never answered from the cache.
				run := newEnrichSession(enrichSessionOptions{httpClient: httpClient, email: contactEmail, providers: providerFilter})
				report, err := validateEnrichItems(cmd.Context(), db, run, flagLimit, flagCollection, keyFilter)
				if err != nil {
					return err
				}
				if err := renderEnrichValidationReport(cmd, flags, report); err != nil {
					return err
				}
				// Each provider the run gave up on is named once.
				for _, warning := range append(run.limitWarnings(), run.unavailableWarnings()...) {
					fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+sanitizeForTerminal(warning))
				}
				// The report is printed, but a run in which a provider could
				// not answer is a partial result: exit 13 when some checks
				// were answered, else the providers' own class (7 for rate
				// limits alone, 5 for outages).
				if len(report.Incomplete) > 0 {
					message := fmt.Errorf("validation incomplete: %d provider check(s) got no answer; those items are not counted as validated. Rerun when the providers recover", len(report.Incomplete))
					if report.answered > 0 {
						return markRendered(degradedErr(message))
					}
					return markRendered(enrichNoAnswerExit(errors.Join(report.failures...), message))
				}
				return nil
			}

			// A plain preview fills the cache so the apply run that follows
			// is cheap; an explicit --dry-run promises no writes at all, so
			// it only reads.
			cacheMode := enrichCacheModeOn
			switch {
			case flags.noCache, flags.dryRun && flagRefresh:
				cacheMode = enrichCacheModeOff
			case flags.dryRun:
				cacheMode = enrichCacheModeReadOnly
			case flagRefresh:
				cacheMode = enrichCacheModeRefresh
			}
			var warnings []string
			lookupCache, cacheErr := newEnrichLookupCache(cacheMode)
			if cacheErr != nil {
				warnings = append(warnings, fmt.Sprintf("lookup cache unavailable, every provider is asked again: %v", cacheErr))
			}
			run := newEnrichSession(enrichSessionOptions{httpClient: httpClient, email: contactEmail, match: matchRule, cache: lookupCache, providers: providerFilter})

			var proposals []enrichProposal
			var skipped []enrichOutcome
			var proposalErrs []error
			// Thread collection scope through every selected enrichment
			// category, in the order the categories have always run.
			for _, category := range []struct {
				selected   bool
				name       string
				attachMode string
				pdfDir     string
			}{
				{flagMissingDOI, "missing_doi", "linked-url", ""},
				{flagMissingAbstract, "missing_abstract", "linked-url", ""},
				{flagMissingPDF, "missing_pdf", attachMode, pdfDir},
				{flagRepairPDF, "repair_pdf", attachMode, pdfDir},
				{flagMissingCitation, "missing_citation", "linked-url", ""},
				{flagMissingSubjects, "missing_subjects", "linked-url", ""},
				{flagMissingMesh, "missing_mesh", "linked-url", ""},
				{flagStripProvenance, enrichCategoryStripProvenance, "linked-url", ""},
			} {
				if !category.selected {
					continue
				}
				queueKeys := keyFilter
				if category.name == "repair_pdf" && repairFilter != nil {
					queueKeys = repairFilter
				}
				p, s, buildErr := buildEnrichProposals(cmd.Context(), db, run, category.name, flagLimit, flagCollection, queueKeys, flagEmail, useOpenAlex, useSemanticScholar, category.attachMode, category.pdfDir)
				proposals, skipped = append(proposals, p...), append(skipped, s...)
				if buildErr != nil {
					proposalErrs = append(proposalErrs, buildErr)
				}
				if cmd.Context().Err() != nil {
					break // the envelope below reports the interruption
				}
			}

			// Preserve proposal building and route preview/apply through the shared mutation helper.
			mode := resolveMutationMode(flags)
			var mutator apiMutator
			// The engine starts no operation once the context is cancelled, so
			// an interrupted run needs no write client and no planning read.
			if mode.Apply && cmd.Context().Err() == nil && enrichNeedsAPIMutator(proposals) {
				newClient := flags.newClient
				if flagBatch || wantsPDF && attachMode == "linked-file" {
					// The batched planning read and the linked-file check for an
					// existing child use c.Get, which must read the plane the
					// POST goes to: the desktop shows neither the version nor a
					// child that Zotero got a moment ago.
					newClient = flags.newWriteClient
				}
				c, err := newClient()
				if err != nil {
					return err
				}
				mutator = c
			}
			for i := range proposals {
				proposals[i].provenanceExtra = flagProvenance == enrichProvenanceModeExtra
			}
			ops := enrichPlannedOps(cmd.Context(), proposals, mutator, flags, httpClient)
			restoreContinue := flags.continueOnError
			if wantsPDF && attachMode != "linked-url" {
				flags.continueOnError = true
				defer func() { flags.continueOnError = restoreContinue }()
			}
			var updater *batchItemUpdater
			var runOptions []func(*mutation.Options)
			if flagBatch && mode.Apply && cmd.Context().Err() == nil {
				c, _ := mutator.(*client.Client)
				updater, err = enrichBatchOps(c, proposals, ops, flags)
				if err != nil {
					return err
				}
				runOptions = append(runOptions, func(o *mutation.Options) { o.ContinueOnError = true })
			}
			env, runErr := runMutation(cmd.Context(), flags, "items.enrich", ops, runOptions...)
			if updater != nil {
				runErr = batchRunErr(runErr, updater.Err(), flags)
			}
			// Merge, never replace: runMutation has already put the applied
			// run's run_id here, and journal undo needs it. Only benign skips
			// live in skipped (no match, guarded, nothing to fill); a failed
			// provider lookup is an error, reported below. outcomes classes
			// every queued item, providers and lookup_cache summarise the run.
			journal, _ := env.Journal.(map[string]any)
			if journal == nil {
				journal = map[string]any{}
			}
			if len(skipped) > 0 {
				journal["skipped"] = skipped
			}
			outcomes := run.allOutcomes()
			providers := run.providerSummary()
			cacheSummary := lookupCache.summary()
			journal["outcomes"] = outcomes
			journal["providers"] = providers
			journal["lookup_cache"] = cacheSummary
			env.Journal = journal
			warnings = append(warnings, run.limitWarnings()...)
			warnings = append(warnings, run.unavailableWarnings()...)
			if w := lookupCache.warning(); w != "" {
				warnings = append(warnings, w)
			}
			env.Warnings = append(env.Warnings, warnings...)
			// A run stopped by its caller reports the cancellation (exit 130),
			// not the work-queue read or lookups it cut short as an upstream
			// failure, unless part of the plan already landed.
			if ctxErr := cmd.Context().Err(); ctxErr != nil && (env.Result == nil || env.Result.Summary.Applied == 0) {
				env.OK = false
				// A gate that refused the partial plan (no Result) is not why
				// the run stopped.
				if env.Error == nil || env.Result == nil {
					env.Error = &mutation.Error{Code: "enrich_interrupted", Message: ctxErr.Error()}
				}
				runErr = fmt.Errorf("enrichment interrupted: %w", ctxErr)
			} else if len(proposalErrs) > 0 || enrichOutcomeCounts(outcomes)[enrichOutcomeIncomplete] > 0 {
				runErr = enrichLookupFailure(&env, runErr, proposalErrs, outcomes)
			}
			err = renderMutationResult(cmd, flags, env, runErr, nil)
			if out := cmd.OutOrStdout(); !flags.quiet && !flags.asJSON && isTerminal(out) {
				renderEnrichOutcomes(out, outcomes, providers, cacheSummary)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&flagMissingDOI, "missing-doi", false, "Resolve and add a DOI from CrossRef, OpenAlex, or Semantic Scholar")
	cmd.Flags().BoolVar(&flagMissingAbstract, "missing-abstract", false, "Fill the abstract from CrossRef, OpenAlex, or Semantic Scholar (uses the item's DOI)")
	cmd.Flags().BoolVar(&flagMissingPDF, "missing-pdf", false, "Attach an open-access PDF from Unpaywall as a link or download (uses the item's DOI)")
	cmd.Flags().BoolVar(&flagRepairPDF, "repair-pdf", false, "Re-attach an open-access PDF for named items whose existing attachment file is broken or missing on disk (uses the item's DOI; requires --keys/--keys-from/--scope/--collection)")
	cmd.Flags().BoolVar(&flagMissingCitation, "missing-citation", false, "Fill the core citation fields from CrossRef: creators, title, date, venue, plus volume/issue/pages when the provider has them and the item does not (uses the item's DOI)")
	// No backticks in this usage string: cobra reads a backquoted word as the
	// flag's value placeholder, so `concept/<term>` rendered as if this bool
	// flag took an argument.
	cmd.Flags().BoolVar(&flagMissingSubjects, "missing-subjects", false, "Propose OpenAlex subject terms as automatic concept/<term> tags for untagged items (uses the item's DOI)")
	cmd.Flags().BoolVar(&flagMissingMesh, "missing-mesh", false, "Propose PubMed MeSH descriptors as automatic mesh/<descriptor> tags for items with a PMID or DOI that carry no mesh/ tag yet")
	cmd.Flags().StringVar(&flagAttachMode, "attach-mode", "linked-url", "PDF attachment handling: linked-url or linked-file; stored retro-attachment is handled by `zotio attachments add`")
	cmd.Flags().StringVar(&flagPDFDir, "pdf-dir", "", "Directory for linked-file PDF downloads; responses must be PDF/octet-stream/unspecified Content-Type plus %PDF- magic")
	cmd.Flags().IntVar(&flagLimit, "limit", 25, "Maximum items to process per category (0 = no limit); the default applies only to the whole library, not to a cohort from --scope, --collection, --keys or --keys-from")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)
	// --collection predates --scope and stays supported; it lowers to
	// --scope collection:KEY (see collectionScopeExpr).
	cmd.Flags().StringVar(&flagCollection, "collection", "", "Scope the work queue to items in a collection key")
	cmd.Flags().StringVar(&keys, "keys", "", "Comma-separated exact item keys to enrich")
	cmd.Flags().StringVar(&keysFrom, "keys-from", "", "Read exact item keys from a file or '-' for stdin, then enrich only matching queued items")
	cmd.Flags().StringVar(&flagEmail, "email", "", "Contact email for Unpaywall (required for --missing-pdf), the CrossRef and OpenAlex polite pools and NCBI PubMed for --missing-mesh (optional for those); or set UNPAYWALL_EMAIL")
	cmd.Flags().BoolVar(&flagNoOpenAlex, "no-openalex", false, "Disable the OpenAlex fallback for --missing-doi/--missing-abstract")
	cmd.Flags().BoolVar(&flagNoSemanticScholar, "no-semantic-scholar", false, "Disable the Semantic Scholar fallback for --missing-doi/--missing-abstract")
	cmd.Flags().BoolVar(&flagValidate, "validate", false, "Read-only DOI discrepancy report against CrossRef and OpenCitations")
	cmd.Flags().StringVar(&flagMatch, "match", enrichMatchGuarded, "DOI match rule for --missing-doi: guarded (exact title plus first-creator, year and work-type checks) or title (exact title only, the older rule)")
	cmd.Flags().BoolVar(&flagRefresh, "refresh", false, "Ask every provider again instead of using cached answers; new answers are still cached (the global --no-cache skips the lookup cache entirely)")
	cmd.Flags().StringVar(&flagProviders, "providers", "", "Comma-separated providers to consult (crossref, openalex, semantic_scholar, unpaywall, pubmed, opencitations); default: every provider the selected modes use")
	cmd.Flags().StringVar(&flagProvenance, "provenance", enrichProvenanceModeNone, "Where to record provenance besides the run journal: none (default; Extra is exported into the note field of BibTeX, BibLaTeX and CSL JSON) or extra (append a provenance line to Extra, the older behaviour)")
	cmd.Flags().BoolVar(&flagBatch, "batch", false, "Send up to 50 field fills per request instead of one request per item (DOI, abstract, citation and --provenance extra writes; PDF attachments, tags and --strip-provenance stay per item). Each item keeps its own version guard and conflict; implies --continue-on-error and refuses --max-failures")
	cmd.Flags().BoolVar(&flagStripProvenance, "strip-provenance", false, "Remove the provenance lines earlier runs appended to Extra (\"zotio: ... added via ... on YYYY-MM-DD\") from the items in scope; asks no provider")

	return cmd
}

// enrichLookupFailure folds failed and incomplete lookups (and unreadable
// local rows) into the envelope: ok:false with an error entry, and the same
// non-zero exit the process returns. The message groups the items by
// category and reason, one clause per group; per-item detail stays in
// journal.outcomes. Benign skips never reach here; they stay in
// journal.skipped with ok:true.
//
// When the apply itself failed (a conflict, a gate refusal, the journal
// barrier, a missing write key), its exit code stands: the lookup problems
// are added beside it in the envelope and as one warning on stderr.
// Otherwise a run in which any item was answered (an incomplete item was) or
// part of the plan applied exits 13 (partial), and a run with no answer at
// all exits by what the providers said: every failure a rate limit exits 7,
// auth failures (401/403) exit 4, other client errors (400, ...) exit 2,
// transport failures and 5xx exit 5, and an unreadable local row exits 1.
func enrichLookupFailure(env *mutation.Envelope, runErr error, lookupErrs []error, outcomes []enrichOutcome) error {
	joined := errors.Join(lookupErrs...)
	summary := enrichOutcomeSummary(outcomes)
	if summary == "" && joined != nil {
		summary = joined.Error()
	}
	message := errors.New(summary)
	code := "enrich_lookup_failed"
	if joined == nil {
		code = "enrich_lookup_incomplete"
	}
	env.OK = false
	if runErr != nil {
		if env.Error == nil {
			env.Error = &mutation.Error{Code: code, Message: summary}
		}
		env.Warnings = append(env.Warnings, "provider lookups were also incomplete: "+summary)
		return errors.Join(runErr, message)
	}
	if env.Error == nil {
		env.Error = &mutation.Error{Code: code, Message: summary}
	}
	if enrichAnswered(outcomes) || (env.Result != nil && env.Result.Summary.Applied > 0) {
		return degradedErr(message)
	}
	return enrichNoAnswerExit(joined, message)
}

// enrichNoAnswerExit gives message the exit class of a run in which no
// provider answered anything, read from the failed lookups in joined.
func enrichNoAnswerExit(joined, message error) error {
	switch enrichLookupExitCode(joined) {
	case 7:
		return rateLimitErr(message)
	case 4:
		return authErr(message)
	case 2:
		return usageErr(message)
	case 5:
		return apiErr(message)
	default:
		return message
	}
}

var enrichProviderStatusRE = regexp.MustCompile(`\bHTTP (\d{3})\b`)

// enrichLookupExitCode ranks the failed lookups in err. When every failure
// is a rate limit (a 429, or a provider skipped after its 429 wait budget)
// it returns 7. Otherwise it returns the most specific class: auth (4) over
// client error (2) over upstream failure (5, rate limits included) over
// everything else (1). A lookup with no status is a transport, decode or
// cancellation failure, which counts as upstream.
func enrichLookupExitCode(err error) int {
	rank := map[int]int{4: 4, 2: 3, 5: 2, 1: 1}
	best := 1
	consider := func(code int) {
		if rank[code] > rank[best] {
			best = code
		}
	}
	rateOnly, sawFailure := true, false
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			for _, inner := range multi.Unwrap() {
				walk(inner)
			}
			return
		}
		sawFailure = true
		var providerErr *enrichProviderError
		if !errors.As(e, &providerErr) {
			rateOnly = false
			return
		}
		walkEnrichErrors(providerErr.err, func(leaf error) {
			var lookup *enrichLookupError
			status := enrichFailureStatus(leaf)
			if (errors.As(leaf, &lookup) && lookup.RateLimited) || status == http.StatusTooManyRequests {
				consider(5)
				return
			}
			rateOnly = false
			switch {
			case status == 0:
				consider(5)
			case status == http.StatusUnauthorized || status == http.StatusForbidden:
				consider(4)
			case status == http.StatusRequestTimeout || status >= 500:
				consider(5)
			case status >= 400:
				consider(2)
			default:
				consider(5)
			}
		})
	}
	walk(err)
	if sawFailure && rateOnly {
		return 7
	}
	return best
}

func enrichTimeout(t time.Duration) time.Duration {
	if t <= 0 {
		return 30 * time.Second
	}
	return t
}

// repairPDFFindings reduces a library health report to the findings that
// --repair-pdf is the fix for. A citekey conflict names an item whose PDF is
// fine, and a file that vanished is recovered from storage, not replaced by
// another copy. Any other key list is returned as it is.
func repairPDFFindings(data []byte) ([]byte, error) {
	var report struct {
		Findings []Finding `json:"findings"`
	}
	if !keysInputIsJSON(data) || json.Unmarshal(data, &report) != nil || len(report.Findings) == 0 {
		return data, nil
	}
	repairs := slices.DeleteFunc(report.Findings, func(f Finding) bool {
		if f.RecommendedAction != nil {
			return !strings.Contains(f.RecommendedAction.Command, "--repair-pdf")
		}
		return f.Kind != "" && f.Kind != "broken_attachment_file"
	})
	if len(repairs) == 0 {
		return nil, usageErr(errors.New("the findings name no attachment that --repair-pdf can fix; it repairs the broken_attachment_file findings of 'zotio library health --verify-files --json' that recommend it"))
	}
	return json.Marshal(map[string]any{"findings": repairs})
}

// enrichKeyFilter parses direct or file-provided keys into an allow-set for
// exact remediation without widening back to the whole missing-* work queue.
func enrichKeyFilter(ctx context.Context, keys, keysFrom string, stdin io.Reader) (map[string]bool, error) {
	var (
		selected []string
		err      error
	)
	if strings.TrimSpace(keys) != "" {
		selected, err = parseMissingPDFKeys(keys)
	} else if keysFrom != "" {
		selected, err = resolveKeys(ctx, nil, keysFrom, stdin)
	}
	if err != nil {
		return nil, err
	}
	if len(selected) == 0 {
		return nil, nil
	}
	allow := make(map[string]bool, len(selected))
	for _, key := range selected {
		allow[key] = true
	}
	return allow, nil
}

func filterEnrichRowsByKeys(rows []map[string]any, allow map[string]bool) []map[string]any {
	if allow == nil {
		return rows
	}
	filtered := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if allow[sqlStringValue(row["key"])] {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

// buildEnrichProposals resolves proposals for one category over the audit work
// queue. It loads each candidate's full payload from the local store so the
// provider has title/creators/DOI/version, then dispatches to the resolver.
// Carry collection and exact key scopes into the work queue, filtering before
// provider lookups so remediation stays bounded and cheap. Every queued item's
// outcome is recorded on the session, in queue order.
func buildEnrichProposals(ctx context.Context, db localQueryStore, s *enrichSession, category string, limit int, collection string, keyFilter map[string]bool, email string, useOpenAlex bool, useSemanticScholar bool, attachMode string, pdfDir string) ([]enrichProposal, []enrichOutcome, error) {
	rows, err := enrichWorkQueueForKeys(ctx, db, category, enrichProbeLimit(limit), collection, keyFilter)
	if err != nil {
		return nil, nil, fmt.Errorf("querying %s work queue: %w", category, err)
	}
	rows = s.limitQueue(rows, category, limit)

	// Each candidate triggers an independent
	// CrossRef/Unpaywall lookup, so resolve them through a bounded fan-out
	// instead of sequentially. The session's per-provider limiters pace the
	// workers together. FanoutRun preserves source order, so proposal
	// ordering is unchanged; the apply step stays sequential to avoid
	// hammering the Zotero write API.
	type result struct {
		prop     enrichProposal
		outcome  enrichOutcome
		resolved bool
		failure  error
	}
	results, fanoutErrs := cliutil.FanoutRun(ctx, rows,
		func(row map[string]any) string { return sqlStringValue(row["key"]) },
		func(ctx context.Context, row map[string]any) (result, error) {
			key := sqlStringValue(row["key"])
			raw, gerr := db.Get("items", key)
			if errors.Is(gerr, store.ErrNotFound) {
				return result{outcome: enrichOutcome{Key: key, Category: category, Outcome: enrichOutcomeSkipped, Reason: "item not found in local store"}}, nil
			}
			if gerr != nil {
				return result{}, &enrichLocalReadError{err: gerr}
			}
			version, data := enrichItemFields(raw)
			title := stringFromMap(data, "title")
			prop, miss, resolveErr := resolveEnrichment(ctx, s, category, key, version, data, email, useOpenAlex, useSemanticScholar, attachMode, pdfDir)
			prop.identity = newEnrichIdentity(category, data)
			if resolveErr != nil {
				fallback := ""
				if category == "missing_mesh" {
					fallback = "PubMed"
				}
				return result{
					failure: &enrichProviderError{err: resolveErr},
					outcome: enrichOutcome{
						Key: key, Title: title, Category: category, Outcome: enrichOutcomeLookupFailed,
						Reason: resolveErr.Error(), Failures: enrichFailuresFrom(resolveErr, fallback),
					},
				}, nil
			}
			if miss.Reason != "" {
				miss.Key, miss.Title, miss.Category = key, title, category
				return result{outcome: miss}, nil
			}
			return result{prop: prop, resolved: true, outcome: enrichOutcome{Key: key, Title: title, Category: category, Outcome: enrichOutcomeResolved, Source: prop.Source, Reason: prop.Note}}, nil
		})

	bySource := make(map[string]result, len(results))
	for _, r := range results {
		bySource[r.Source] = r.Value
	}
	failedBySource := make(map[string]error, len(fanoutErrs))
	for _, fanoutErr := range fanoutErrs {
		failedBySource[fanoutErr.Source] = fanoutErr.Err
	}

	var proposals []enrichProposal
	var skipped []enrichOutcome
	var buildErrs []error
	outcomes := make([]enrichOutcome, 0, len(rows))
	for _, row := range rows {
		key := sqlStringValue(row["key"])
		if r, ok := bySource[key]; ok {
			outcomes = append(outcomes, r.outcome)
			switch {
			case r.resolved:
				proposals = append(proposals, r.prop)
			case r.failure != nil:
				// A failed provider lookup is not a "no match": it becomes a
				// command error (and an error entry on the envelope), so the
				// run cannot exit clean after an outage.
				buildErrs = append(buildErrs, fmt.Errorf("enriching item %s (%s): %w", key, category, r.failure))
			case r.outcome.Outcome == enrichOutcomeIncomplete:
				// Partial, not benign: it stays out of the skip list and
				// makes the run exit 13 (see enrichLookupFailure).
			default:
				skipped = append(skipped, r.outcome)
			}
			continue
		}
		fanoutErr, ok := failedBySource[key]
		if !ok {
			continue
		}
		var localReadErr *enrichLocalReadError
		if errors.As(fanoutErr, &localReadErr) {
			buildErrs = append(buildErrs, fmt.Errorf("loading enrichment item %s: %w", key, fanoutErr))
			outcomes = append(outcomes, enrichOutcome{
				Key: key, Category: category, Outcome: enrichOutcomeLookupFailed, Reason: fanoutErr.Error(),
				Failures: []enrichFailure{{Provider: "local store", Error: fanoutErr.Error()}},
			})
			continue
		}
		// Only a cancelled lookup (or a recovered panic), which carries
		// neither error type, stays a skip.
		skip := enrichOutcome{Key: key, Category: category, Outcome: enrichOutcomeSkipped, Reason: fmt.Sprintf("resolving enrichment: %v", fanoutErr)}
		outcomes = append(outcomes, skip)
		skipped = append(skipped, skip)
	}
	s.addOutcomes(outcomes)
	return proposals, skipped, errors.Join(buildErrs...)
}

const enrichKeyChunkSize = 900

// enrichWorkQueueForKeys keeps exact remediation scopes in SQL rather than
// materializing the full work queue. SQLite caps bound variables, so large
// key selections run as separately ordered chunks before applying the global
// result limit.
func enrichWorkQueueForKeys(ctx context.Context, db localQueryStore, category string, limit int, collection string, keyFilter map[string]bool) ([]map[string]any, error) {
	if category == enrichCategoryStripProvenance {
		return queryEnrichProvenanceItems(ctx, db, limit, collection, keyFilter)
	}
	if keyFilter == nil {
		return enrichWorkQueue(ctx, db, category, limit, collection)
	}

	keys := make([]string, 0, len(keyFilter))
	for key, allowed := range keyFilter {
		if allowed {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}

	// The citation queue is filtered in Go, not in SQL, so it has no bound-
	// variable ceiling and must not be chunked: each chunk would re-run the
	// whole query and append the same rows again.
	if category == "missing_citation" {
		rows, err := queryCitationEnrichCandidates(ctx, db, 0, collection)
		if err != nil {
			return nil, err
		}
		return applyEnrichQueueLimit(filterEnrichRowsByKeys(rows, keyFilter), limit), nil
	}
	sort.Strings(keys)

	rows := make([]map[string]any, 0, len(keys))
	for start := 0; start < len(keys); start += enrichKeyChunkSize {
		end := min(start+enrichKeyChunkSize, len(keys))
		chunk, err := queryEnrichWorkQueueKeyChunk(ctx, db, category, collection, keys[start:end])
		if err != nil {
			return nil, err
		}
		rows = append(rows, chunk...)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		left, right := rows[i]["date_added"], rows[j]["date_added"]
		if left == nil {
			return false
		}
		if right == nil {
			return true
		}
		return sqlStringValue(left) > sqlStringValue(right)
	})
	return applyEnrichQueueLimit(rows, limit), nil
}

// applyEnrichQueueLimit caps a work queue assembled in Go. The SQL paths cap
// themselves with LIMIT; the chunked and Go-filtered paths cannot, because the
// cap applies to the merged result rather than to any one query.
func applyEnrichQueueLimit(rows []map[string]any, limit int) []map[string]any {
	if limit > 0 && len(rows) > limit {
		return rows[:limit]
	}
	return rows
}

// enrichProbeLimit asks a queue for one row more than --limit, which shows
// whether the limit left anything out.
func enrichProbeLimit(limit int) int {
	if limit <= 0 {
		return limit
	}
	return limit + 1
}

// queryEnrichWorkQueueKeyChunk must select exactly what the unkeyed queue in
// enrichWorkQueue selects, only narrowed to the given keys: a cohort passed
// through --scope/--keys is a filter on the queue, never a second definition of
// "missing". Both arms therefore carry libraryTopLevelItemsPredicate, the same
// guard queryMissingDOIItems/queryMissingAbstractItems apply. Without it a
// child attachment or a standalone note named in the key set joined the
// missing-abstract queue, and enrichment proposed an abstract for a PDF.
func queryEnrichWorkQueueKeyChunk(ctx context.Context, db localQueryStore, category, collection string, keys []string) ([]map[string]any, error) {
	switch category {
	case "missing_doi":
		query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + libraryTopLevelItemsPredicate + `
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND item_type IN ('journalArticle', 'conferencePaper', 'preprint')
	AND (json_extract(data, '$.data.DOI') IS NULL OR TRIM(json_extract(data, '$.data.DOI')) = '')`
		args := enrichCollectionFilterArgs(&query, "data", collection)
		query += `
	AND id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)
ORDER BY date_added DESC`
		for _, key := range keys {
			args = append(args, key)
		}
		return db.QueryRawContext(ctx, query, args...)
	case "missing_abstract":
		query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + libraryTopLevelItemsPredicate + `
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND (json_extract(data, '$.data.abstractNote') IS NULL OR TRIM(json_extract(data, '$.data.abstractNote')) = '')`
		args := enrichCollectionFilterArgs(&query, "data", collection)
		query += `
	AND id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)
ORDER BY date_added DESC`
		for _, key := range keys {
			args = append(args, key)
		}
		return db.QueryRawContext(ctx, query, args...)
	case "missing_pdf":
		return queryMissingPDFItemsForKeys(ctx, db, "", 0, collection, keys)
	case "repair_pdf":
		return queryRepairPDFItemsForKeys(ctx, db, 0, collection, keys)
	case "missing_subjects":
		return queryMissingTagsItemsForKeys(ctx, db, 0, collection, keys)
	case "missing_mesh":
		return queryMissingMeshItems(ctx, db, 0, collection, keys)
	default:
		return nil, fmt.Errorf("unknown category %q", category)
	}
}

// enrichWorkQueue returns the candidate rows for a category, reusing the audit
// queries so enrichment and reporting share one definition of "missing".
// Pass collection scope to category-specific missing-item queries.
func enrichWorkQueue(ctx context.Context, db localQueryStore, category string, limit int, collection string) ([]map[string]any, error) {
	switch category {
	case "missing_doi":
		return queryMissingDOIItems(ctx, db, limit, collection)
	case "missing_abstract":
		return queryMissingAbstractItems(ctx, db, limit, collection)
	case "missing_pdf":
		return queryMissingPDFItems(ctx, db, "", limit, collection)
	case "repair_pdf":
		// Unreachable in practice: the command refuses --repair-pdf without a
		// key set or scope, so this arm never sees an unkeyed queue. Name it
		// anyway rather than returning "unknown category" for a real one.
		return nil, fmt.Errorf("repair_pdf has no library-wide work queue: name the broken items with --keys/--keys-from/--scope")
	case "missing_subjects":
		return queryMissingTagsItemsScoped(ctx, db, limit, collection)
	case "missing_mesh":
		return queryMissingMeshItems(ctx, db, limit, collection, nil)
	case "missing_citation":
		return queryCitationEnrichCandidates(ctx, db, limit, collection)
	default:
		return nil, fmt.Errorf("unknown category %q", category)
	}
}

// enrichValidationIncomplete names one provider check that could not be
// answered for one item: a transport failure, a 5xx or 429, an undecodable
// body. It is not a finding about the metadata, and the item is not counted as
// validated while one is outstanding.
type enrichValidationIncomplete struct {
	Key      string `json:"key"`
	DOI      string `json:"doi"`
	Provider string `json:"provider"`
	Error    string `json:"error"`
}

type enrichValidationReport struct {
	// Validated counts DOI items whose every provider check was answered.
	Validated      int       `json:"validated"`
	Findings       []Finding `json:"findings"`
	UnverifiedDOIs []string  `json:"unverified_dois"`
	// Incomplete lists the checks no provider answered, so an outage cannot
	// read as a clean pass.
	Incomplete []enrichValidationIncomplete `json:"incomplete"`
	// answered counts the checks a provider answered; the exit code reads it.
	answered int
	// failures are the unanswered checks as lookup errors, for the exit class.
	failures []error
}

// Validation mode uses the local enrichment selection path but narrows it to DOI-bearing items.
func queryEnrichValidationItems(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')) AS doi,
	COALESCE(json_extract(data, '$.data.extra'), '') AS extra,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND (TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')) != ''
		OR json_extract(data, '$.data.extra') LIKE '%doi%')`
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC`
	rows, err := queryItemsAuditRows(ctx, db, query, 0, args...)
	if err != nil {
		return nil, err
	}
	// A type without a DOI field, such as a book, keeps its DOI in Extra. SQL
	// cannot parse that line, so the limit applies after it is read.
	rows = slices.DeleteFunc(rows, func(row map[string]any) bool {
		if sqlStringValue(row["doi"]) == "" {
			row["doi"] = extraDOI(sqlStringValue(row["extra"]))
		}
		delete(row, "extra")
		return row["doi"] == ""
	})
	return applyEnrichQueueLimit(rows, limit), nil
}

// Read-only discrepancy pass for stored DOI metadata without building mutation operations.
func validateEnrichItems(ctx context.Context, db localQueryStore, s *enrichSession, limit int, collection string, keyFilter map[string]bool) (enrichValidationReport, error) {
	report := enrichValidationReport{
		Findings:       []Finding{},
		UnverifiedDOIs: []string{},
		Incomplete:     []enrichValidationIncomplete{},
	}
	// The key filter runs in Go, so a SQL LIMIT has to come off whenever a
	// selection is present: it would spend the budget on rows the filter then
	// drops and validate fewer items than the selection actually holds.
	queueLimit := enrichProbeLimit(limit)
	if keyFilter != nil {
		queueLimit = 0
	}
	rows, err := queryEnrichValidationItems(ctx, db, queueLimit, collection)
	if err != nil {
		return report, fmt.Errorf("querying validation work queue: %w", err)
	}
	rows = s.limitQueue(filterEnrichRowsByKeys(rows, keyFilter), "validate", limit)

	type outcome struct {
		validated     bool
		findings      []Finding
		unverifiedDOI string
		incomplete    []enrichValidationIncomplete
		answered      int
		failures      []error
	}
	results, fanoutErrs := cliutil.FanoutRun(ctx, rows,
		func(row map[string]any) string { return sqlStringValue(row["key"]) },
		func(ctx context.Context, row map[string]any) (outcome, error) {
			key := sqlStringValue(row["key"])
			raw, err := db.Get("items", key)
			// Absence stays a skip, as it was before the fan-out: this pass
			// validates what it can read, and a row the mirror no longer holds
			// (pruned by a concurrent sync) is not a validation failure. A real
			// read failure is still reported rather than silently dropped.
			if errors.Is(err, store.ErrNotFound) {
				return outcome{}, nil
			}
			if err != nil {
				return outcome{}, fmt.Errorf("loading validation item: %w", err)
			}
			_, data := enrichItemFields(raw)
			doiField := normalizeDOI(stringFromMap(data, "DOI"))
			doi := cmp.Or(doiField, extraDOI(stringFromMap(data, "extra")))
			if doi == "" {
				return outcome{}, nil
			}

			result := outcome{}
			// --providers can leave one of the two checks out; an item is
			// then validated against the provider that was consulted.
			var work crossRefWork
			var crossRefFound bool
			var crossRefErr error
			if s.uses(providerCrossRef) {
				work, crossRefFound, crossRefErr = lookupCrossRefWork(ctx, s, doi, "validate-titles", nil)
				if crossRefErr != nil {
					result.incomplete = append(result.incomplete, enrichValidationIncomplete{Key: key, DOI: doi, Provider: "crossref", Error: crossRefErr.Error()})
					result.failures = append(result.failures, &enrichProviderError{err: crossRefErr})
				} else {
					result.answered++
				}
			}
			// CrossRef answering "no such record" (404/410) leaves nothing to
			// compare, but it is an answer, not an outage.
			if crossRefFound {
				storedTitle := strings.TrimSpace(stringFromMap(data, "title"))
				providerTitle := work.fullTitle()
				if providerTitle != "" && !slices.ContainsFunc(work.titles(), func(title string) bool {
					return normalizeTitleForMatch(storedTitle) == normalizeTitleForMatch(title)
				}) {
					result.findings = append(result.findings, enrichValidationFinding(key, storedTitle, "title", storedTitle, providerTitle, "crossref"))
				}
				storedYear := firstFourDigitYear(stringFromMap(data, "date"))
				providerYear := crossRefYear(work.Published)
				if providerYear != "" && storedYear != providerYear {
					result.findings = append(result.findings, enrichValidationFinding(key, stringFromMap(data, "title"), "year", storedYear, providerYear, "crossref"))
				}
				// Render gaps: CrossRef carries the value and the item's copy is
				// blank. This is the measuring surface for the fields
				// citationIncompletePredicate deliberately refuses to assert
				// locally, so the fixer writes nothing no check has verified.
				for _, name := range citationRenderFields[stringFromMap(data, "itemType")] {
					if strings.TrimSpace(stringFromMap(data, name)) != "" {
						continue
					}
					if value := citationRenderFromCrossRef(name, work); value != "" {
						result.findings = append(result.findings, enrichValidationFinding(key, stringFromMap(data, "title"), name, "", value, "crossref"))
					}
				}
				for i := range result.findings {
					if finding := &result.findings[i]; finding.Autofixable && doiField == "" {
						// --missing-citation reads the DOI field only.
						finding.Autofixable = false
						finding.RecommendedAction = &RecommendedAction{Text: "Fill the field in Zotero from the provider record"}
					}
				}
			}
			if s.uses(enrichProviderOpenCitations) {
				registered, openCitationsErr := resolveDOIRegisteredViaOpenCitations(ctx, s, doi)
				if openCitationsErr != nil {
					result.incomplete = append(result.incomplete, enrichValidationIncomplete{Key: key, DOI: doi, Provider: "opencitations", Error: openCitationsErr.Error()})
					result.failures = append(result.failures, &enrichProviderError{err: openCitationsErr})
				} else {
					result.answered++
					if !registered {
						result.unverifiedDOI = key + ":" + doi
						result.findings = append(result.findings, enrichValidationFinding(key, stringFromMap(data, "title"), "doi_registration", doi, "not_registered", "opencitations"))
					}
				}
			}
			// A lookup cut short by cancellation is the run being stopped, not
			// a provider outage: surface it as the worker's error.
			if err := ctx.Err(); err != nil {
				return outcome{}, err
			}
			result.validated = len(result.incomplete) == 0
			return result, nil
		})

	// FanoutRun returns successful outcomes in row order. Merge them here so
	// report ordering stays byte-identical and no worker mutates shared slices.
	for _, result := range results {
		// Findings from a provider that did answer stay in the report even
		// when the other one did not; only the validated count waits for both.
		report.Incomplete = append(report.Incomplete, result.Value.incomplete...)
		report.Findings = append(report.Findings, result.Value.findings...)
		if result.Value.unverifiedDOI != "" {
			report.UnverifiedDOIs = append(report.UnverifiedDOIs, result.Value.unverifiedDOI)
		}
		if result.Value.validated {
			report.Validated++
		}
		report.answered += result.Value.answered
		report.failures = append(report.failures, result.Value.failures...)
	}
	return report, FanoutReportErrors(fanoutErrs)
}

func enrichValidationFinding(key, title, field, stored, provider, source string) Finding {
	finding := Finding{
		Kind:     "validation_discrepancy",
		Severity: sevInfo,
		ItemKey:  key,
		Title:    strings.TrimSpace(title),
		Evidence: map[string]any{
			"field":    field,
			"stored":   stored,
			"provider": provider,
		},
		Source:            FindingSource{Kind: source},
		RecommendedAction: &RecommendedAction{Text: "Review the stored metadata in Zotero against the provider record"},
	}
	// A blank local field is a gap the fixer closes; a field that DISAGREES
	// with the provider is a judgement call, and auto-overwriting a title or a
	// year the operator may have corrected by hand would be a data loss. Only
	// the gap gets an autofix route.
	if stored == "" && provider != "" {
		finding.Autofixable = true
		finding.RecommendedAction = &RecommendedAction{Command: "zotio items enrich --missing-citation --keys-from -"}
	}
	return finding
}

// Validation mode emits machine-readable reports in JSON mode and a compact human summary otherwise.
func renderEnrichValidationReport(cmd *cobra.Command, flags *rootFlags, report enrichValidationReport) error {
	for _, finding := range report.Findings {
		if action := finding.RecommendedAction; action != nil {
			action.Command = libraryScopedCommand(flags, action.Command)
		}
	}
	if flags.asJSON {
		data, err := json.Marshal(report)
		if err != nil {
			return err
		}
		return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Validated %d DOI item(s); %d finding(s); %d DOI(s) not registered in OpenCitations.\n", report.Validated, len(report.Findings), len(report.UnverifiedDOIs))
	if len(report.Incomplete) > 0 {
		fmt.Fprintf(out, "Incomplete: %d provider check(s) got no answer and are not counted as validated:\n", len(report.Incomplete))
		for _, gap := range report.Incomplete {
			fmt.Fprintf(out, "  %s %s (%s): %s\n", sanitizeForTerminal(gap.Key), sanitizeForTerminal(gap.DOI), gap.Provider, sanitizeForTerminal(gap.Error))
		}
	}
	return nil
}

// resolveEnrichment dispatches to the provider for a category and returns a
// proposal, an unresolved outcome (a non-empty Reason), or an error. The
// outcome means at least one provider answered: not_found (every consulted
// provider answered and none had usable metadata), incomplete (some answered,
// others could not be consulted), guarded or ambiguous (a DOI candidate the
// match rule refused), or skipped (the item has nothing to look up). The
// error means no provider answered, so the item's metadata is unknown, not
// absent.
func resolveEnrichment(ctx context.Context, s *enrichSession, category, key string, version any, data map[string]any, email string, useOpenAlex bool, useSemanticScholar bool, attachMode string, pdfDir string) (enrichProposal, enrichOutcome, error) {
	if category == enrichCategoryStripProvenance {
		return resolveStripProvenance(key, version, data)
	}
	title := stringFromMap(data, "title")
	useOpenAlex = useOpenAlex && s.uses(providerOpenAlex)
	useSemanticScholar = useSemanticScholar && s.uses(providerSemanticScholar)
	useCrossRef := s.uses(providerCrossRef)
	// lookupErrs collects failed provider lookups and answeredBy the
	// providers that did answer. A later provider that finds a result still
	// wins; without one, the two together decide the outcome.
	var lookupErrs []error
	var answeredBy []string
	note := func(provider string, err error) {
		if err != nil {
			lookupErrs = append(lookupErrs, err)
			return
		}
		answeredBy = append(answeredBy, provider)
	}
	skip := func(reason string) (enrichProposal, enrichOutcome, error) {
		return enrichProposal{}, enrichOutcome{Outcome: enrichOutcomeSkipped, Reason: reason}, nil
	}
	// unanswered reports an item no provider resolved. Every consulted
	// provider answered: the outcome stands. Some answered and others failed:
	// incomplete, with the answer and the providers that were not consulted.
	// None answered: the failures are the result.
	unanswered := func(outcome enrichOutcome, answer string) (enrichProposal, enrichOutcome, error) {
		failed := errors.Join(lookupErrs...)
		if failed == nil {
			return enrichProposal{}, outcome, nil
		}
		if len(answeredBy) == 0 {
			return enrichProposal{}, enrichOutcome{}, failed
		}
		notConsulted := enrichNotConsultedFrom(failed)
		reason := enrichIncompleteReason(answer, answeredBy, notConsulted)
		if outcome.Outcome == enrichOutcomeGuarded || outcome.Outcome == enrichOutcomeAmbiguous {
			reason = outcome.Reason + "; " + reason
		}
		return enrichProposal{}, enrichOutcome{
			Outcome: enrichOutcomeIncomplete, Reason: reason, CandidateDOI: outcome.CandidateDOI,
			AnsweredBy: answeredBy, NotConsulted: notConsulted,
		}, nil
	}
	miss := func(reason, answer string) (enrichProposal, enrichOutcome, error) {
		return unanswered(enrichOutcome{Outcome: enrichOutcomeNotFound, Reason: reason}, answer)
	}
	switch category {
	case "missing_doi":
		if title == "" {
			return skip("no title to search for a DOI")
		}
		// The decision carries every provider's rejected DOIs and any
		// ambiguity forward, so a later provider cannot accept a DOI an
		// earlier one's evidence refused.
		decision := newEnrichDOIDecision(s.match)
		doi, source := "", ""
		consider := func(provider string, m enrichDOIMatch, err error) bool {
			note(provider, err)
			if err != nil {
				return false
			}
			if accepted := decision.consider(m); accepted != "" {
				doi, source = accepted, provider
				return true
			}
			return false
		}
		ok := false
		if useCrossRef {
			m, err := resolveDOIViaCrossRef(ctx, s, data)
			ok = consider("CrossRef", m, err)
		}
		if !ok && useOpenAlex {
			m, err := resolveDOIViaOpenAlex(ctx, s, data, email)
			ok = consider("OpenAlex", m, err)
		}
		if !ok && useSemanticScholar {
			m, err := resolveDOIViaSemanticScholar(ctx, s, data)
			ok = consider("Semantic Scholar", m, err)
		}
		if !ok {
			if refused := decision.refusal(); refused != nil {
				return unanswered(enrichOutcome{Outcome: refused.Outcome, Reason: refused.Reason, CandidateDOI: refused.CandidateDOI}, "no accepted match")
			}
			return miss("no confident CrossRef/OpenAlex/Semantic Scholar title match", "no match")
		}
		return enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionPatch,
			Source: source, Note: "DOI " + doi,
			Fields:  map[string]any{"DOI": doi},
			version: version,
			extra:   stringFromMap(data, "extra"),
		}, enrichOutcome{}, nil

	case "missing_abstract":
		doi := normalizeDOI(stringFromMap(data, "DOI"))
		if doi == "" {
			return skip("no DOI to look up abstract")
		}
		abstract, ok, source := "", false, ""
		if useCrossRef {
			a, found, err := resolveAbstractViaCrossRef(ctx, s, doi)
			note("CrossRef", err)
			abstract, ok, source = a, found, "CrossRef"
		}
		if !ok && useOpenAlex {
			a, ok2, err := resolveAbstractViaOpenAlex(ctx, s, doi, email)
			note("OpenAlex", err)
			if ok2 {
				abstract, ok, source = a, true, "OpenAlex"
			}
		}
		if !ok && useSemanticScholar {
			a, ok2, err := resolveAbstractViaSemanticScholar(ctx, s, doi)
			note("Semantic Scholar", err)
			if ok2 {
				abstract, ok, source = a, true, "Semantic Scholar"
			}
		}
		if !ok {
			return miss("no abstract on CrossRef, OpenAlex, or Semantic Scholar for this DOI", "no abstract")
		}
		return enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionPatch,
			Source: source, Note: fmt.Sprintf("abstract (%d chars)", len(abstract)),
			Fields:  map[string]any{"abstractNote": abstract},
			version: version,
			extra:   stringFromMap(data, "extra"),
		}, enrichOutcome{}, nil

	case "missing_citation":
		// A DOI is the only safe identity anchor here. The --missing-doi
		// resolver matches on a title, but a citation-incomplete item may
		// lack creators AND date AND venue, so a title match has far less
		// corroboration and a wrong match writes a wrong reference — the very
		// failure this check exists to catch.
		doi := normalizeDOI(stringFromMap(data, "DOI"))
		if doi == "" {
			return skip("no DOI to look up citation fields; run --missing-doi first")
		}
		// A record that carries none of the fields this item lacks is a
		// short-lived answer: CrossRef may add them later.
		work, found, err := lookupCrossRefWork(ctx, s, doi, "citation", func(w crossRefWork) bool { return len(citationEnrichFields(data, w)) > 0 })
		if err != nil {
			return enrichProposal{}, enrichOutcome{}, err
		}
		if !found {
			return miss("no CrossRef record for this DOI", "no answer")
		}
		fields := citationEnrichFields(data, work)
		if len(fields) == 0 {
			return miss("CrossRef supplied none of the citation fields this item lacks", "no answer")
		}
		return enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionPatch,
			Source: "CrossRef", Note: "citation fields " + strings.Join(sortedFieldNames(fields), ", "),
			Fields:  fields,
			version: version,
			extra:   stringFromMap(data, "extra"),
		}, enrichOutcome{}, nil

	case "missing_subjects":
		// OpenAlex only. CrossRef carries no subject vocabulary, and the
		// concepts OpenAlex assigns are discipline-agnostic, which is what an
		// untagged library needs; the biomedical MeSH route is the separate
		// missing_mesh category below.
		doi := normalizeDOI(stringFromMap(data, "DOI"))
		if doi == "" {
			return skip("no DOI to look up subject terms; run --missing-doi first")
		}
		if !useOpenAlex {
			return skip("subject terms come from OpenAlex, which --no-openalex disabled")
		}
		tags, ok, err := resolveSubjectsViaOpenAlex(ctx, s, doi, email)
		if err != nil {
			return enrichProposal{}, enrichOutcome{}, err
		}
		if !ok {
			return miss(fmt.Sprintf("OpenAlex has no concepts scoring at least %.2f for this DOI", minOpenAlexConceptScore), "no answer")
		}
		return enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionTag,
			Source: "OpenAlex", Note: "subject tags " + strings.Join(tags, ", "),
			Tags:    tags,
			version: version,
			extra:   stringFromMap(data, "extra"),
		}, enrichOutcome{}, nil

	case "missing_mesh":
		tags, source, reason, err := resolveMeshViaPubMed(ctx, s, data, email)
		if err != nil {
			return enrichProposal{}, enrichOutcome{}, err
		}
		if reason != "" {
			switch reason {
			case pubmedNoIdentifierReason, pubmedAllTagsPresentReason:
				return skip(reason)
			case pubmedAmbiguousDOIReason:
				return enrichProposal{}, enrichOutcome{Outcome: enrichOutcomeAmbiguous, Reason: reason}, nil
			}
			return miss(reason, "no answer")
		}
		return enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionTag,
			Source: source, Note: "MeSH tags " + strings.Join(tags, ", "),
			Tags:    tags,
			version: version,
			extra:   stringFromMap(data, "extra"),
		}, enrichOutcome{}, nil

	// repair_pdf resolves and attaches exactly as missing_pdf does; only the
	// work queue differs, because the item already HAS a PDF child whose file
	// is broken. The new child is an additional attachment: Zotero has no
	// re-point operation for a broken one, and deleting it would discard the
	// annotations stored against it.
	case "missing_pdf", "repair_pdf":
		doi := normalizeDOI(stringFromMap(data, "DOI"))
		if doi == "" {
			return skip("no DOI to look up open-access PDF")
		}
		if email == "" {
			email = enrichUnpaywallEmail()
		}
		if email == "" {
			return skip("Unpaywall requires a contact email (--email or UNPAYWALL_EMAIL)")
		}
		var pdfURL string
		var ok bool
		var err error
		if attachMode == "linked-file" {
			pdfURL, ok, err = resolveDownloadPDFViaUnpaywall(ctx, s, doi, email)
		} else {
			pdfURL, ok, err = resolvePDFViaUnpaywall(ctx, s, doi, email)
		}
		if err != nil {
			return enrichProposal{}, enrichOutcome{}, err
		}
		if !ok {
			return miss("no open-access PDF found on Unpaywall", "no answer")
		}
		p := enrichProposal{
			Key: key, Title: title, Category: category, Action: enrichActionAttach,
			Source: "Unpaywall", Note: pdfURL, AttachMode: attachMode, DownloadURL: pdfURL,
		}
		switch attachMode {
		case "linked-file":
			p.PDFPath = filepath.Join(pdfDir, key+".pdf")
			p.Note = fmt.Sprintf("linked-file -> %s (download %q)", p.PDFPath, pdfURL)
			return p, enrichOutcome{}, nil
		default:
			p.AttachMode = "linked-url"
			p.Attachment = map[string]any{
				"itemType":    "attachment",
				"linkMode":    "linked_url",
				"title":       "Open-access PDF (Unpaywall)",
				"url":         pdfURL,
				"parentItem":  key,
				"contentType": "application/pdf",
			}
			return p, enrichOutcome{}, nil
		}
	}
	return skip("unknown category")
}

// enrichFieldBlank is the one rule for "this field may be filled": the planner
// reads the mirror item with it and apply reads the live item with it.
func enrichFieldBlank(data map[string]any, name string) bool {
	if name == "creators" {
		creators, _ := data[name].([]any)
		return len(creators) == 0
	}
	if strings.TrimSpace(stringFromMap(data, name)) != "" {
		return false
	}
	if name == "DOI" {
		if _, hasField := data[name]; !hasField {
			return extraDOI(stringFromMap(data, "extra")) == ""
		}
	}
	return true
}

// citationEnrichFields returns the citation-core fields the STORED item lacks
// and CrossRef can supply. Every test reads the stored item, never what the
// provider returned: a Zotero PATCH replaces a whole field, and `creators` is
// an array, so proposing creators for an item that already has them would
// destroy the operator's own names. An item joins this queue for any single
// missing field, so filling only the blank ones is the whole point.
//
// `extra` is never a key here. applyEnrichProposalWithContext overwrites
// body["extra"] with the provenance line, so an `extra` field would be
// silently dropped.
func citationEnrichFields(data map[string]any, work crossRefWork) map[string]any {
	fields := map[string]any{}
	if enrichFieldBlank(data, "creators") {
		if resolved := crossRefCreators(work.Author); len(resolved) > 0 {
			fields["creators"] = resolved
		}
	}
	if enrichFieldBlank(data, "title") {
		if title := firstCrossRefString(work.Title, ""); title != "" {
			fields["title"] = title
		}
	}
	if enrichFieldBlank(data, "date") {
		if year := crossRefYear(work.Published); year != "" {
			fields["date"] = year
		}
	}
	// The venue field name is per item type, so it comes from the same table
	// that generates the check's SQL. A type absent from that table has no
	// venue requirement and contributes nothing.
	if field, ok := citationVenueFields[stringFromMap(data, "itemType")]; ok {
		if enrichFieldBlank(data, field) {
			if venue := citationVenueFromCrossRef(field, work); venue != "" {
				fields[field] = venue
			}
		}
	}
	// Render fields: filled only when the item's own type defines them, the
	// item's copy is blank, AND CrossRef actually carries a value. That last
	// condition is the whole reason these are not in the check predicate - an
	// article-number journal has no volume, so "blank locally" alone proves
	// nothing and a local-only assertion would gate CI on a field the venue
	// never had.
	for _, field := range citationRenderFields[stringFromMap(data, "itemType")] {
		if !enrichFieldBlank(data, field) {
			continue
		}
		if value := citationRenderFromCrossRef(field, work); value != "" {
			fields[field] = value
		}
	}
	return fields
}

// citationVenueFromCrossRef maps a CrossRef work onto the one venue field the
// item's own type defines. A preprint's `repository` has no CrossRef
// counterpart: posted-content carries an institution or a group title, and
// neither reliably names the repository. That arm therefore resolves to
// nothing and the item is reported as a skip rather than filled with a guess.
func citationVenueFromCrossRef(field string, work crossRefWork) string {
	switch field {
	case "publicationTitle":
		return firstCrossRefString(work.ContainerTitle, "")
	case "bookTitle", "proceedingsTitle":
		volume, _ := crossRefVolumeTitle(work.ContainerTitle)
		return volume
	case "publisher":
		return strings.TrimSpace(html.UnescapeString(work.Publisher))
	default:
		return ""
	}
}

// citationRenderFromCrossRef maps a CrossRef work onto one Zotero render field.
// CrossRef names the page range `page`; Zotero names it `pages`.
func citationRenderFromCrossRef(field string, work crossRefWork) string {
	switch field {
	case "volume":
		return strings.TrimSpace(work.Volume)
	case "issue":
		return strings.TrimSpace(work.Issue)
	case "pages":
		return strings.TrimSpace(work.Page)
	default:
		return ""
	}
}

// sortedFieldNames keeps a proposal's note stable across runs; ranging a Go
// map directly would reorder it on every call.
func sortedFieldNames(fields map[string]any) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func applyEnrichProposalWithContext(ctx context.Context, downloader enrichPDFDownloader, c apiMutator, p *enrichProposal, flags *rootFlags) (string, any, error) {
	switch p.Action {
	case enrichActionPatch:
		if c == nil {
			err := errors.New("missing API client")
			return "failed", err.Error(), err
		}
		// The proposal came from the local mirror. Resolve both Extra and the
		// version from the write plane so this wholesale field replacement
		// preserves live content and guards the PATCH in the write plane's
		// independent version space.
		return applyEnrichFieldPatch(ctx, c, p, flags)
	case enrichActionAttach:
		if reader, ok := c.(writePlaneReader); ok && p.identity != (enrichIdentity{}) {
			raw, _, err := reader.GetFromWriteBaseWithVersionContext(ctx, replacePathParam("/items/{itemKey}", "itemKey", p.Key), nil)
			if err != nil {
				return enrichErrorStatus(err)
			}
			_, liveData := enrichItemFields(raw)
			if conflict := enrichIdentityConflict(flags, p, liveData); conflict != nil {
				return "conflict", conflict, nil
			}
		}
		switch p.AttachMode {
		case "", "linked-url":
			if c == nil {
				err := errors.New("missing API client")
				return "failed", err.Error(), err
			}
			// The work queue is a mirror query, so it cannot see a child this
			// or an earlier run created since the last sync: re-running the
			// command (the natural retry after a partial failure) would
			// otherwise hang another copy of the same open-access link on the
			// item. Reconcile against the live write plane before posting, and
			// send a token derived from parent and URL, which Zotero refuses
			// once it has finished an earlier request that carried it.
			writer, ok := c.(linkedURLWriter)
			if !ok {
				err := errors.New("attaching an open-access PDF requires the Zotero write client to reconcile existing children")
				return "failed", err.Error(), err
			}
			existing, reconcileErr := findLinkedURLAttachment(ctx, writer, p.Key, p.DownloadURL)
			if reconcileErr != nil {
				return enrichErrorStatus(reconcileErr)
			}
			if existing != "" {
				return "no_op", map[string]any{"existing_attachment": existing, "url": p.DownloadURL}, nil
			}
			baseToken := writeToken("zotio.items.enrich.linked-url", p.Key, p.DownloadURL)
			var resp json.RawMessage
			for generation := 0; ; generation++ {
				var err error
				resp, _, err = writer.PostWithHeaders("/items", []map[string]any{p.Attachment}, map[string]string{"Zotero-Write-Token": writeTokenGeneration(baseToken, generation)})
				if err == nil {
					break
				}
				var apiErr *client.APIError
				if client.IsAmbiguousWriteError(err) || (errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusPreconditionFailed) {
					// The token may already have committed the child. Only the
					// live children can say.
					existing, rerr := findLinkedURLAttachment(ctx, writer, p.Key, p.DownloadURL)
					if rerr == nil && existing != "" {
						return "applied", map[string]any{"existing_attachment": existing, "url": p.DownloadURL}, nil
					}
					// A used token with no live attachment left means the
					// earlier one was deleted: a deliberate re-add takes the
					// next token.
					if rerr == nil && apiErr != nil && generation+1 < writeTokenMaxGenerations {
						continue
					}
					err = fmt.Errorf("creating linked-url attachment: %w; the write for %s under %s may have been submitted but no matching attachment was found; review the item in Zotero before re-running", err, p.DownloadURL, p.Key)
					return "conflict", unknownWriteOutcome(err.Error(), nil), err
				}
				return enrichErrorStatus(err)
			}
			// A Zotero batch write answers HTTP 200 even when it rejects the
			// element, so the only record of the outcome is the body. Require
			// the created key, exactly as ensureLinkedAttachment does for the
			// linked-file sibling: a `failed` entry or a response naming no
			// key means no attachment exists, and "applied" would journal a
			// write that never happened.
			if failErr := batchWriteFailuresError("creating linked-url attachment", decodeBatchWriteResponse(resp).Failed); failErr != nil {
				return enrichErrorStatus(failErr)
			}
			if _, ok := createdItemKey(resp); !ok {
				return enrichErrorStatus(errors.New("could not read created linked-url attachment key from /items response"))
			}
			return "applied", nil, nil
		case "linked-file":
			if c == nil {
				err := errors.New("missing API client")
				return "failed", err.Error(), err
			}
			if strings.TrimSpace(p.PDFPath) == "" {
				err := errors.New("missing PDF destination path")
				return "failed", err.Error(), err
			}
			if err := os.MkdirAll(filepath.Dir(p.PDFPath), 0o755); err != nil {
				return "failed", err.Error(), err
			}
			// Only a file this call wrote may be removed again: an earlier
			// attachment may point to one that was already here.
			downloaded := false
			// Reuse a PDF left by a prior attempt (e.g. an ambiguous create
			// whose response was lost): ensureLinkedAttachment reconciles the
			// write token idempotently, while re-downloading would abort on the
			// no-clobber guard and block every retry.
			if _, statErr := os.Stat(p.PDFPath); statErr == nil {
				if err := enrichPDFHasMagic(p.PDFPath); err != nil {
					return "failed", err.Error(), err
				}
			} else if err := downloader.download(ctx, p.DownloadURL, p.PDFPath, maxEnrichPDFBytes); err != nil {
				return "failed", err.Error(), err
			} else {
				downloaded = true
			}
			writeClient, ok := c.(*client.Client)
			if !ok {
				err := errors.New("linked-file attachment requires a Zotero write client")
				return "failed", err.Error(), err
			}
			req, err := newLinkedFileRequest(p.Key, p.PDFPath, filepath.Base(p.PDFPath))
			if err != nil {
				return "failed", err.Error(), err
			}
			key, created, err := ensureLinkedAttachment(writeClient, req, flags)
			if err != nil {
				if !downloaded {
					err = fmt.Errorf("creating linked-file attachment: %w; kept %s, which was there before this run", err, p.PDFPath)
				} else if linkedAttachmentCreationConfirmedAbsent(err) {
					if cleanupErr := os.Remove(p.PDFPath); cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
						err = fmt.Errorf("creating linked-file attachment: %w; could not remove downloaded file %s: %w", err, p.PDFPath, cleanupErr)
					} else {
						err = fmt.Errorf("creating linked-file attachment: %w; removed downloaded file %s after Zotero confirmed no attachment was created", err, p.PDFPath)
					}
				} else {
					err = fmt.Errorf("creating linked-file attachment: %w; kept downloaded file %s because attachment creation may have succeeded", err, p.PDFPath)
				}
				var conflict *storedConflictError
				if errors.As(err, &conflict) {
					return "conflict", unknownWriteOutcome(err.Error(), nil), err
				}
				return "failed", err.Error(), err
			}
			if !created {
				// No "key" entry: the engine would adopt it as the op's key.
				return "no_op", map[string]any{"existing_attachment": key, "path": p.PDFPath}, nil
			}
			return "applied", map[string]any{"path": p.PDFPath}, nil
		default:
			err := fmt.Errorf("unsupported PDF attach mode %q", p.AttachMode)
			return "failed", err.Error(), err
		}
	case enrichActionTag:
		writeClient, ok := c.(*client.Client)
		if !ok || writeClient == nil {
			err := errors.New("subject tags require the Zotero write client")
			return "failed", err.Error(), err
		}
		return applyEnrichSubjectTags(ctx, writeClient, p, flags)
	case enrichActionStripProvenance:
		if c == nil {
			err := errors.New("missing API client")
			return "failed", err.Error(), err
		}
		return applyEnrichStripProvenance(ctx, c, p)
	}
	return "no_op", "unknown enrichment action", nil
}

// applyEnrichSubjectTags merges subject tags into an item and, with
// --provenance extra, records provenance in the same PATCH.
//
// It cannot reuse applyItemTagAdd: that helper reads the current tags with a
// plain GET, which under hybrid routing hits the DESKTOP plane while the PATCH
// is routed to the Web API. `items tags add` is safe because it holds a client
// built by newWriteClient; enrich builds its client with newClient, so the
// read must be pinned to the write plane here (write_precondition.go:16-33).
//
// With --provenance extra it also writes Extra: the automatic tag type and the
// `concept/` prefix mark a tag as managed but name neither the provider nor
// the date. Tags and Extra go in ONE patch so a partial apply cannot leave a
// tag with no provenance line. Without it the journal alone names them.
func applyEnrichSubjectTags(ctx context.Context, c *client.Client, p *enrichProposal, flags *rootFlags) (string, any, error) {
	path := replacePathParam("/items/{itemKey}", "itemKey", p.Key)
	currentData, version, err := c.GetFromWriteBaseWithVersionContext(ctx, path, nil)
	if err != nil {
		return "failed", err.Error(), err
	}
	currentTags, err := itemDataTags(currentData)
	if err != nil {
		return "failed", err.Error(), err
	}
	_, liveData := enrichItemFields(currentData)
	if conflict := enrichIdentityConflict(flags, p, liveData); conflict != nil {
		return "conflict", conflict, nil
	}
	nextTags := copyItemTags(currentTags)
	added := make([]string, 0, len(p.Tags))
	for _, tag := range p.Tags {
		if itemHasTag(currentTags, tag) {
			continue
		}
		nextTags = append(nextTags, map[string]any{"tag": tag, "type": 1})
		added = append(added, tag)
	}
	if len(added) == 0 {
		// The mirror said the item was untagged; the live item already has
		// every proposed term. Nothing to write, and no provenance to record
		// for a write that did not happen.
		return "no_op", map[string]any{"tags": "already present"}, nil
	}
	body := map[string]any{"tags": nextTags}
	line := ""
	if p.provenanceExtra {
		// Extra is a wholesale replace, so the provenance line must be
		// appended to the LIVE value. `p.extra` came from the mirror, which
		// can be older than the item; using it would delete anything written
		// to Extra since the last sync, such as a Better BibTeX "Citation
		// Key:" line.
		live := *p
		live.extra = stringFromMap(liveData, "extra")
		// Name only the terms this write added, so a term that landed on the
		// live item since the last sync is not credited to the provider.
		live.Tags = added
		var extra string
		extra, line = enrichProvenanceExtra(&live)
		body["extra"] = extra
	}
	// Journal undo needs the inverse of exactly this write: the terms it added,
	// not every proposed term, and the provenance line only if this write put
	// it there.
	revert := make([]mutation.Change, 0, len(added)+1)
	for _, tag := range added {
		revert = append(revert, mutation.Change{Field: "tags", Remove: tag, TagType: 1})
	}
	p.revert = withExtraLineRevert(revert, line)
	// The tags and Extra above were derived from currentData, so the write must
	// be guarded by the version that read returned. Resolving a fresh version
	// here would let a tag or Extra edit made since the read pass the
	// precondition and be overwritten by this stale payload.
	snapshot := &enrichWriteSnapshotMutator{
		apiMutator: c,
		reader:     c,
		path:       path,
		data:       currentData,
		version:    version,
		pending:    true,
	}
	return patchWithWritePlaneVersion(ctx, snapshot, path, body)
}

// enrichPDFHasMagic validates a retained PDF before it is reused on retry,
// reading only the 5-byte header so a large file is never buffered.
func enrichPDFHasMagic(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("reopening downloaded PDF: %w", err)
	}
	defer f.Close()
	magic := make([]byte, 5)
	if _, err := io.ReadFull(f, magic); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if string(magic) != "%PDF-" {
		return fmt.Errorf("existing file %s is not a PDF (missing %%PDF- header)", path)
	}
	return nil
}

// linkedAttachmentCreationConfirmedAbsent reports the API outcomes for which
// Zotero definitively rejected the create before creating a child. Every other
// outcome (including timeouts, 5xx, 409, 412, and 429) is ambiguous and must
// retain the local PDF because it may already be a linked attachment target.
func linkedAttachmentCreationConfirmedAbsent(err error) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable,
		http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// apiMutator is the subset of *client.Client used to apply enrichments; a small
// interface keeps the apply step unit-testable without a live server. It
// includes the write-plane precondition surface because a key-based Zotero
// write must carry an If-Unmodified-Since-Version read from the plane the
// write is routed to (see write_precondition.go).
// linkedURLWriter is what the linked-url attach needs beyond apiMutator: a
// write-plane children read to reconcile against, and a POST that carries a
// Zotero-Write-Token.
type linkedURLWriter interface {
	writePlaneReader
	PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
}

type apiMutator interface {
	Patch(path string, body any) (json.RawMessage, int, error)
	PatchWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
	Post(path string, body any) (json.RawMessage, int, error)
}

// enrichWriteSnapshotMutator lets patchWithWritePlaneVersion consume a
// write-plane item read that the enrich path already needed for live Extra.
// Only the first matching read uses the snapshot. A retry after an ambiguous
// PATCH delegates to the real reader so reconciliation observes current state.
type enrichWriteSnapshotMutator struct {
	apiMutator
	reader  writePlaneReader
	path    string
	data    json.RawMessage
	version int
	pending bool
}

func (m *enrichWriteSnapshotMutator) GetFromWriteBaseWithVersionContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, int, error) {
	if m.pending && path == m.path {
		m.pending = false
		return m.data, m.version, nil
	}
	return m.reader.GetFromWriteBaseWithVersionContext(ctx, path, params)
}

func applyEnrichFieldPatch(ctx context.Context, c apiMutator, p *enrichProposal, flags *rootFlags) (string, any, error) {
	path := replacePathParam("/items/{itemKey}", "itemKey", p.Key)
	reader, ok := c.(writePlaneReader)
	if !ok {
		err := fmt.Errorf("client for %s cannot read the write plane; refusing to write without an If-Unmodified-Since-Version precondition", path)
		return "failed", err.Error(), err
	}
	currentData, version, err := reader.GetFromWriteBaseWithVersionContext(ctx, path, nil)
	if err != nil {
		return classifyWriteError(err)
	}
	var current map[string]any
	if err := json.Unmarshal(currentData, &current); err != nil {
		err = fmt.Errorf("decoding write-plane item %s: %w", path, err)
		return "failed", err.Error(), err
	}
	liveData := current
	if inner, ok := current["data"].(map[string]any); ok {
		liveData = inner
	}

	if conflict := enrichIdentityConflict(flags, p, liveData); conflict != nil {
		return "conflict", conflict, nil
	}
	body := enrichFieldPatchBody(p, liveData)
	if body == nil {
		return "no_op", enrichAlreadyFilledReason(), nil
	}

	snapshot := &enrichWriteSnapshotMutator{
		apiMutator: c,
		reader:     reader,
		path:       path,
		data:       currentData,
		version:    version,
		pending:    true,
	}
	return patchWithWritePlaneVersion(ctx, snapshot, path, body)
}

// enrichFieldPatchBody builds the field-fill write body from the live item.
// The proposal was planned against the mirror, which can be older than the
// item, so only the planned fields still blank in liveData are written: p.Fields
// shrinks to those, and p.revert and p.effective record their inverse and what
// was sent. It returns nil when none remain and nothing must be written. The
// per-item PATCH and the --batch array POST share it, so their journals and
// undo cannot drift.
func enrichFieldPatchBody(p *enrichProposal, liveData map[string]any) map[string]any {
	kept := make(map[string]any, len(p.Fields))
	body := make(map[string]any, len(p.Fields)+1)
	for k, v := range p.Fields {
		if enrichFieldBlank(liveData, k) {
			kept[k], body[k] = v, v
		}
	}
	if len(kept) == 0 {
		return nil
	}
	p.Fields = kept
	p.effective = enrichProposalChanges(*p)
	line := ""
	if p.provenanceExtra {
		live := *p
		live.extra = stringFromMap(liveData, "extra")
		var extra string
		extra, line = enrichProvenanceExtra(&live)
		body["extra"] = extra
	}
	// Journal undo restores each field to what the live item held a moment
	// ago, not to what the possibly stale mirror said it held.
	p.revert = enrichFieldRevert(p.Fields, liveData, line)
	return body
}

func enrichAlreadyFilledReason() map[string]any {
	return map[string]any{
		"code":    "already_filled",
		"message": "the live item already holds every planned field (changed since the last sync); nothing written",
	}
}

func enrichNeedsAPIMutator(proposals []enrichProposal) bool {
	for _, proposal := range proposals {
		switch proposal.Action {
		case enrichActionPatch, enrichActionAttach, enrichActionTag, enrichActionStripProvenance:
			return true
		}
	}
	return false
}

// Convert enrichment proposals into shared mutation operations.
func enrichPlannedOps(ctx context.Context, proposals []enrichProposal, c apiMutator, flags *rootFlags, httpClient *http.Client) []mutation.Op {
	ops := make([]mutation.Op, 0, len(proposals))
	downloader := enrichPDFDownloaderFactory(httpClient)
	date := time.Now().UTC().Format("2006-01-02")
	for i := range proposals {
		proposal := proposals[i]
		detail := enrichOpDetail(proposal, date)
		ops = append(ops, mutation.Op{
			ID:              proposal.Category + ":" + proposal.Key,
			Key:             proposal.Key,
			Kind:            proposal.Category,
			ExpectedVersion: mutationExpectedVersion(proposal.version),
			Changes:         enrichProposalChanges(proposal),
			Detail:          detail,
			Apply: func() (string, any, error) {
				status, reason, err := applyEnrichProposalWithContext(ctx, downloader, c, &proposal, flags)
				// A field fill may keep fewer fields than planned; the
				// journal names the ones it wrote.
				if status == "applied" && proposal.Action == enrichActionPatch {
					detail["fields"] = sortedFieldNames(proposal.Fields)
				}
				return status, reason, err
			},
			// Apply fills proposal.revert for the actions that write fields,
			// tags or Extra; every other action leaves it nil and is not
			// reversible.
			Revert: func() []mutation.Change { return proposal.revert },
			// A field fill records the fields it sent and a strip write the
			// lines it removed from the live Extra; nil (every other action)
			// means the planned changes.
			Effective: func() []mutation.Change { return proposal.effective },
		})
	}
	return ops
}

func enrichProposalChanges(p enrichProposal) []mutation.Change {
	switch p.Action {
	case enrichActionPatch:
		keys := make([]string, 0, len(p.Fields))
		for key := range p.Fields {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		changes := make([]mutation.Change, 0, len(keys))
		for _, key := range keys {
			changes = append(changes, mutation.Change{Field: key, Add: p.Fields[key]})
		}
		// Extra is built from a fresh write-plane read during Apply. The mirror
		// value in p.extra can be stale, so omit Extra from the planned replay.
		// The next sync then accepts the write plane's authoritative value.
		return changes
	case enrichActionAttach:
		switch p.AttachMode {
		case "linked-file":
			return []mutation.Change{{Field: "attachment", Add: fmt.Sprintf("linked-file -> %s (download %q)", p.PDFPath, p.DownloadURL)}}
		default:
			// linked-url POSTs a NEW CHILD attachment item; the parent's own
			// fields (including its real "url" field) are never touched by
			// Zotero. Record the child body under a synthetic, non-schema
			// field name so the mirror can never mistake it for a real
			// parent-item field and replay it onto the parent's data.
			return []mutation.Change{{Field: "attachment", Add: p.Attachment}}
		}
	case enrichActionTag:
		// TagType 1 marks the tag automatic, which is how a managed subject
		// term stays distinguishable from a tag the operator typed. The
		// mirror replays these as tag additions, never as a tags array.
		changes := make([]mutation.Change, 0, len(p.Tags))
		for _, tag := range p.Tags {
			changes = append(changes, mutation.Change{Field: "tags", Add: tag, TagType: 1})
		}
		// Extra is built from a fresh write-plane read during Apply. Do not
		// replay the mirror-derived p.extra; the next sync supplies the
		// authoritative value.
		return changes
	case enrichActionStripProvenance:
		// One removal per provenance line the mirror's Extra holds; Apply
		// recomputes them from the live Extra and records what it removed
		// (see proposal.effective).
		return enrichStripChanges(enrichProvenanceLines(p.extra))
	default:
		return nil
	}
}

func enrichErrorStatus(err error) (string, any, error) {
	// Single source of truth for 412/428 -> "conflict" lives in
	// write_precondition.go; keep this name for existing call sites.
	return classifyWriteError(err)
}

func mutationExpectedVersion(version any) int {
	switch v := version.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	default:
		return 0
	}
}

// enrichProvenanceLine is the audit-trail line appended to Extra on apply. It
// names the fields actually written: a reader auditing a bibliography needs to
// know which values came from a provider rather than from them, and the
// citation category writes a different subset for every item.
func enrichProvenanceLine(p *enrichProposal) string {
	field := "DOI"
	switch p.Category {
	case "missing_abstract":
		field = "abstract"
	case "missing_citation":
		field = strings.Join(sortedFieldNames(p.Fields), "+")
	case "missing_subjects":
		// Name the terms, not just "tags": the point of the line is that a
		// reader can tell which tags came from a provider rather than them,
		// and the automatic tag type alone does not say which provider or
		// when.
		field = "subject tags " + strings.Join(p.Tags, "+")
	case "missing_mesh":
		// The terms can run to a dozen or more, so the line carries the count;
		// the PMID in the source ties it to the PubMed record that lists them.
		field = fmt.Sprintf("MeSH tags (%d)", len(p.Tags))
	}
	return fmt.Sprintf("zotio: %s added via %s on %s", field, p.Source, time.Now().UTC().Format("2006-01-02"))
}

// enrichProvenanceExtra returns the new Extra value: the item's existing Extra
// (always preserved — it carries user data such as Better BibTeX "Citation
// Key:" lines) with the provenance line appended, plus the line this call
// added. added is empty when an identical line was already present (a
// same-day re-run), even one an editor gave a CRLF terminator: the earlier
// write owns that line, so undoing this one must not delete it.
func enrichProvenanceExtra(p *enrichProposal) (extra, added string) {
	line := enrichProvenanceLine(p)
	existing := strings.TrimRight(p.extra, "\n")
	if existing == "" {
		return line, line
	}
	for _, l := range strings.Split(existing, "\n") {
		if strings.TrimSuffix(l, "\r") == line {
			return existing, "" // identical provenance already recorded (same-day re-run)
		}
	}
	return existing + "\n" + line, line
}

// extraLineField names the synthetic change that carries one whole line of an
// item's Extra. It is the only way undo can say "remove the provenance line
// this run added": Extra is a free-text field the enrich write replaced in
// full, so an Add/Remove pair on "extra" itself would clobber the user's
// other lines on replay.
const extraLineField = "extra_line"

// withExtraLineRevert appends the removal of the line a write added to Extra.
// An empty line means the write added none, so there is nothing to remove.
func withExtraLineRevert(revert []mutation.Change, line string) []mutation.Change {
	if line == "" {
		return revert
	}
	return append(revert, mutation.Change{Field: extraLineField, Remove: line})
}

// enrichFieldRevert builds the inverse of a field PATCH: each written field
// goes back to the value the live item held before the write (Add), and only
// while it still holds the value the run wrote (Remove). It returns nil, so
// the op stays refused as before, when a written value is not a string: undo
// has no way to restore anything else.
func enrichFieldRevert(fields, live map[string]any, line string) []mutation.Change {
	revert := make([]mutation.Change, 0, len(fields)+1)
	for _, name := range sortedFieldNames(fields) {
		written, ok := fields[name].(string)
		if !ok {
			return nil
		}
		revert = append(revert, mutation.Change{Field: name, Add: stringFromMap(live, name), Remove: written})
	}
	return withExtraLineRevert(revert, line)
}

// removeExtraLine deletes the first line of extra equal to line, together with
// that line's own separator, and reports whether it found one. It is the exact
// inverse of enrichProvenanceExtra on a trimmed Extra: no blank line is left
// behind and every other byte, including lines the user added after the
// provenance line, is kept.
//
// Lines are split on LF, and a trailing CR is not part of the line's content:
// an editor that rewrote Extra with CRLF separators still matches. A line
// takes the separator after it with it, so the other lines keep their own CRLF
// terminators; the last line has none, so it takes the CRLF before it instead.
func removeExtraLine(extra, line string) (string, bool) {
	if line == "" {
		return extra, false
	}
	lines := strings.Split(extra, "\n")
	for i, l := range lines {
		if strings.TrimSuffix(l, "\r") != line {
			continue
		}
		if i == len(lines)-1 && i > 0 {
			lines[i-1] = strings.TrimSuffix(lines[i-1], "\r")
		}
		return strings.Join(append(lines[:i:i], lines[i+1:]...), "\n"), true
	}
	return extra, false
}

type enrichPDFResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type enrichPDFDownloader struct {
	client    *http.Client
	resolver  enrichPDFResolver
	dialGuard func(net.IP) error
}

func newEnrichPDFDownloader(client *http.Client) enrichPDFDownloader {
	return enrichPDFDownloader{
		client:    client,
		resolver:  net.DefaultResolver,
		dialGuard: rejectNonPublicPDFIP,
	}
}

func (d enrichPDFDownloader) download(ctx context.Context, rawURL, destPath string, maxBytes int64) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid PDF URL: %w", err)
	}
	if _, err := os.Stat(destPath); err == nil {
		return fmt.Errorf("refusing to clobber existing file %s", destPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking %s: %w", destPath, err)
	}
	if enrichPDFURLSafetyCheck != nil {
		if err := enrichPDFURLSafetyCheck(ctx, u); err != nil {
			return err
		}
	}
	clientCopy, releaseTransport, err := d.guardedClient()
	if err != nil {
		return err
	}
	defer releaseTransport()
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if enrichPDFURLSafetyCheck != nil {
			return enrichPDFURLSafetyCheck(req.Context(), req.URL)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := clientCopy.Do(req)
	if err != nil {
		return fmt.Errorf("downloading PDF: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("downloading PDF: HTTP %d", resp.StatusCode)
	}
	if err := validateEnrichPDFContentType(resp.Header.Get("Content-Type")); err != nil {
		return err
	}
	return writePDFResponse(resp.Body, destPath, maxBytes)
}

// guardedClient returns a client whose transport dials only vetted
// destinations, plus a release func the caller must invoke when the download
// finishes. Release is load-bearing: the guarded transport is cloned per call
// (its DialContext closes over this downloader's resolver, so a shared cache
// would bind the wrong guard), and an unreleased clone strands its own
// connection pool of idle sockets in long-running zotio-mcp/watch processes.
func (d enrichPDFDownloader) guardedClient() (*http.Client, func(), error) {
	base := d.client
	if base == nil {
		base = http.DefaultClient
	}
	clientCopy := *base
	if d.dialGuard == nil {
		// Shares the caller's transport; closing its idle connections here
		// would evict pooled sockets this call never created.
		return &clientCopy, func() {}, nil
	}
	var transport *http.Transport
	switch t := base.Transport.(type) {
	case nil:
		transport = http.DefaultTransport.(*http.Transport).Clone()
	case *http.Transport:
		transport = t.Clone()
	default:
		return nil, nil, fmt.Errorf("guarding PDF download: unsupported HTTP transport %T", base.Transport)
	}
	// A proxy would resolve the destination outside this process and bypass the
	// destination-address guard, so PDF fetches always connect directly.
	transport.Proxy = nil
	transport.DialContext = d.dialContext
	clientCopy.Transport = transport
	return &clientCopy, transport.CloseIdleConnections, nil
}

func (d enrichPDFDownloader) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("parsing PDF destination %q: %w", address, err)
	}
	resolver := d.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrs, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving PDF destination %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolving PDF destination %s: no addresses", host)
	}
	for _, addr := range addrs {
		if err := d.dialGuard(addr.IP); err != nil {
			return nil, fmt.Errorf("refusing PDF destination %s (%s): %w", host, addr.IP, err)
		}
	}
	var lastErr error
	dialer := &net.Dialer{}
	for _, addr := range addrs {
		target := net.JoinHostPort(addr.IP.String(), port)
		conn, err := dialer.DialContext(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("dialing PDF destination %s: %w", host, lastErr)
}

func rejectNonPublicPDFIP(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("invalid IP address")
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
		(ip.To4() == nil && len(ip) == net.IPv6len && ip[0]&0xfe == 0xfc) {
		return fmt.Errorf("non-public address")
	}
	// RFC 6598 shared address space (100.64.0.0/10) is carrier-grade NAT and
	// Tailscale: not public, and net.IP.IsPrivate does not cover it. This
	// matches outboundHostIsPrivate, which guards --deliver and import fetches.
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64 {
		return fmt.Errorf("non-public address")
	}
	return nil
}

// validateEnrichPDFContentType is the first file-type gate: PDF downloads may
// identify as PDF, generic binary, or omit Content-Type. Other media types are
// rejected before a destination file is created; writePDFResponse then enforces
// the %PDF- magic prefix as the second gate.
func validateEnrichPDFContentType(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return fmt.Errorf("downloaded PDF has invalid Content-Type %q: %w", raw, err)
	}
	switch strings.ToLower(mediaType) {
	case "application/pdf", "application/octet-stream":
		return nil
	default:
		return fmt.Errorf("refusing downloaded PDF with Content-Type %q", mediaType)
	}
}

// writePDFResponse stages the body in a same-directory temporary file and
// publishes it at destPath only after the header, size cap, fsync, and close
// all succeed. A process killed mid-download therefore leaves, at worst, an
// unreferenced temporary file: destPath is either absent or a complete PDF, so
// a retry never meets a truncated file that the no-clobber guard would refuse.
func writePDFResponse(body io.Reader, destPath string, maxBytes int64) error {
	if maxBytes < 5 {
		return fmt.Errorf("PDF size cap must be at least 5 bytes")
	}
	tmpPath, err := stageAtomicOutput(filepath.Dir(destPath), 0o600, func(w io.Writer) error {
		if err := copyPDFBody(w, body, destPath, maxBytes); err != nil {
			return err
		}
		if s, ok := w.(interface{ Sync() error }); ok {
			if err := s.Sync(); err != nil {
				return fmt.Errorf("syncing %s: %w", destPath, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return publishPDFNoClobber(tmpPath, destPath)
}

// copyPDFBody applies the %PDF- magic gate and the size cap while copying.
func copyPDFBody(w io.Writer, body io.Reader, destPath string, maxBytes int64) error {
	header := make([]byte, 5)
	n, err := io.ReadFull(body, header)
	if err != nil {
		return fmt.Errorf("downloaded file is not a PDF: missing %%PDF- header")
	}
	if string(header) != "%PDF-" {
		return fmt.Errorf("downloaded file is not a PDF: missing %%PDF- header")
	}
	written, err := w.Write(header[:n])
	if err != nil {
		return fmt.Errorf("writing %s: %w", destPath, err)
	}
	remaining := maxBytes - int64(written)
	limited := &io.LimitedReader{R: body, N: remaining + 1}
	copied, err := io.Copy(w, limited)
	if err != nil {
		return fmt.Errorf("writing %s: %w", destPath, err)
	}
	if int64(written)+copied > maxBytes {
		return fmt.Errorf("downloaded PDF exceeds size cap of %d bytes", maxBytes)
	}
	return nil
}

// publishPDFNoClobber moves the staged file to destPath without replacing
// anything already there. A hard link fails with EEXIST instead of
// overwriting, which keeps the no-clobber guarantee atomic even if another
// writer creates destPath after the early existence check. Filesystems
// without hard links first claim destPath with an O_EXCL placeholder, so no
// other writer can create it, then rename the staged file over that
// placeholder. The staged file is removed on every path.
func publishPDFNoClobber(tmpPath, destPath string) error {
	defer func() { _ = os.Remove(tmpPath) }()
	err := os.Link(tmpPath, destPath)
	if err == nil {
		return syncPublishedPDFDir(destPath)
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("refusing to clobber existing file %s", destPath)
	}
	placeholder, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("refusing to clobber existing file %s", destPath)
		}
		return fmt.Errorf("publishing %s: %w", destPath, err)
	}
	_ = placeholder.Close()
	if renameErr := os.Rename(tmpPath, destPath); renameErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("publishing %s: %w", destPath, renameErr)
	}
	return syncPublishedPDFDir(destPath)
}

// enrichPDFSyncDir is a seam so tests can observe the directory-sync barrier.
var enrichPDFSyncDir = cliutil.SyncDir

// syncPublishedPDFDir makes the new directory entry durable. The body was
// fsynced before publication, but without this the name itself can vanish on
// power loss after the command reported the PDF as saved. This process just
// created destPath without clobbering anything, so on failure it takes the
// unconfirmed name back and a retry starts clean instead of meeting a file it
// must refuse to replace.
func syncPublishedPDFDir(destPath string) error {
	if err := enrichPDFSyncDir(filepath.Dir(destPath)); err != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("syncing directory of %s: %w", destPath, err)
	}
	return nil
}

func rejectLocalPDFURL(_ context.Context, u *url.URL) error {
	if u == nil {
		return fmt.Errorf("invalid PDF URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("PDF URL must use http or https")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("PDF URL host is empty")
	}
	if strings.EqualFold(host, "localhost") {
		return fmt.Errorf("refusing to download PDF from localhost")
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := rejectNonPublicPDFIP(ip); err != nil {
			return fmt.Errorf("refusing to download PDF from non-public address %s", host)
		}
	}
	return nil
}

// --- providers ---

type crossRefSearchResponse struct {
	Message struct {
		Items []crossRefWork `json:"items"`
	} `json:"message"`
}

// enrichProviderError marks a lookup that could not be answered: a transport
// failure, a non-404 HTTP status (429, 5xx), an undecodable body, or a
// cancelled context. It is distinct from a provider's authoritative "no such
// record", so a failed lookup is reported as an error instead of being
// recorded as proof that the item has no metadata.
type enrichProviderError struct {
	err error
}

func (e *enrichProviderError) Error() string {
	return fmt.Sprintf("provider lookup failed: %v", e.err)
}

func (e *enrichProviderError) Unwrap() error {
	return e.err
}

// lookupCrossRefWork fetches a CrossRef work by DOI through the session:
// (work, true, nil) when the record exists, (zero, false, nil) when CrossRef
// answers that it does not (HTTP 404/410), and an error when CrossRef could
// not answer. field names what the caller reads; has reports whether a work
// carries it, which decides the cache lifetime (a work without the field is a
// negative answer for that field). A nil has means the record itself is the
// answer.
func lookupCrossRefWork(ctx context.Context, s *enrichSession, doi, field string, has func(crossRefWork) bool) (crossRefWork, bool, error) {
	rawURL := enrichCrossRefBase + "/works/" + url.PathEscape(doi)
	key := enrichQueryKey(providerCrossRef, "work/"+field, rawURL)
	var work crossRefWork
	if found, hit := s.cached(providerCrossRef, key, &work); hit && enrichWorkDOIAgrees(doi, work.DOI) {
		return work, found, nil
	}
	if s.email != "" {
		rawURL += "?" + url.Values{"mailto": {s.email}}.Encode()
	}
	var resp crossRefWorkResponse
	status, err := s.fetchJSON(ctx, providerCrossRef, "work lookup", rawURL, &resp)
	if err != nil {
		return crossRefWork{}, false, err
	}
	found := status >= 200 && status < 300
	if !found {
		resp.Message = crossRefWork{}
	} else if !enrichWorkDOIAgrees(doi, resp.Message.DOI) {
		return crossRefWork{}, false, s.provider(providerCrossRef).lookupErr(0, errors.New("work lookup returned a different DOI"))
	}
	// Enrichment never reads the reference list; leave it out of the cache.
	resp.Message.Reference = nil
	s.remember(key, found, found && (has == nil || has(resp.Message)), resp.Message)
	return resp.Message, found, nil
}

// resolveDOIViaCrossRef searches CrossRef by bibliographic query and matches
// the hits against the item under the session's match rule. A provider
// failure is returned as an error, never as a missing match.
func resolveDOIViaCrossRef(ctx context.Context, s *enrichSession, data map[string]any) (enrichDOIMatch, error) {
	title := stringFromMap(data, "title")
	if title == "" {
		return enrichDOIMatch{Outcome: enrichOutcomeNotFound, Provider: "CrossRef"}, nil
	}
	q := title
	if author := firstCreatorFamily(data); author != "" {
		q += " " + author
	}
	query := url.Values{"query.bibliographic": {q}, "rows": {"5"}}
	rawURL := enrichCrossRefBase + "/works?" + query.Encode()
	key := enrichQueryKey(providerCrossRef, "doi-search-titles", rawURL)
	var candidates []enrichCandidate
	if _, hit := s.cached(providerCrossRef, key, &candidates); !hit {
		if s.email != "" {
			query.Set("mailto", s.email) // CrossRef "polite pool"
			rawURL = enrichCrossRefBase + "/works?" + query.Encode()
		}
		var resp crossRefSearchResponse
		status, err := s.fetchJSON(ctx, providerCrossRef, "DOI search", rawURL, &resp)
		if err != nil {
			return enrichDOIMatch{}, err
		}
		if status >= 200 && status < 300 {
			candidates = crossRefCandidates(resp.Message.Items)
		}
		s.remember(key, true, enrichHasTitleMatch(data, candidates), candidates)
	}
	return matchEnrichCandidates(data, "CrossRef", candidates, s.match), nil
}

func crossRefCandidates(works []crossRefWork) []enrichCandidate {
	candidates := make([]enrichCandidate, 0, len(works))
	for _, w := range works {
		if len(w.Title) == 0 || w.DOI == "" {
			continue
		}
		doi := normalizeDOI(w.DOI)
		c := enrichCandidate{DOI: doi, Title: w.Title[0], AltTitles: w.titles()[1:], RawType: w.Type}
		c.WorkType = enrichDOIWorkType(doi, crossRefWorkType(w.Type))
		if len(w.Author) > 0 {
			c.Family, c.AuthorName = w.Author[0].Family, w.Author[0].Name
		}
		c.Year, _ = strconv.Atoi(crossRefYear(w.Published))
		candidates = append(candidates, c)
	}
	return candidates
}

// resolveAbstractViaCrossRef fetches a work by DOI and returns its abstract with
// JATS XML markup stripped.
func resolveAbstractViaCrossRef(ctx context.Context, s *enrichSession, doi string) (string, bool, error) {
	work, found, err := lookupCrossRefWork(ctx, s, doi, "abstract", func(w crossRefWork) bool { return stripJATS(w.Abstract) != "" })
	if err != nil || !found {
		return "", false, err
	}
	abstract := stripJATS(work.Abstract)
	if abstract == "" {
		return "", false, nil
	}
	return abstract, true, nil
}

type unpaywallResponse struct {
	BestOA struct {
		URLForPDF string `json:"url_for_pdf"`
		URL       string `json:"url"`
	} `json:"best_oa_location"`
}

// lookupUnpaywall fetches Unpaywall's record for a DOI. kind names the
// attach mode and pick the URL that mode can use; the cache lifetime follows
// that usable result, so a record with only a link the mode refuses is a
// 7-day answer.
func lookupUnpaywall(ctx context.Context, s *enrichSession, doi, email, kind string, pick func(unpaywallResponse) string) (unpaywallResponse, bool, error) {
	u := enrichUnpaywallBase + "/" + url.PathEscape(doi) + "?" + url.Values{"email": {email}}.Encode()
	key := enrichQueryKey(enrichProviderUnpaywall, "oa-location/"+kind, u)
	var resp unpaywallResponse
	if found, hit := s.cached(enrichProviderUnpaywall, key, &resp); hit {
		return resp, found, nil
	}
	status, err := s.fetchJSON(ctx, enrichProviderUnpaywall, "open-access lookup", u, &resp)
	if err != nil {
		return unpaywallResponse{}, false, err
	}
	found := status >= 200 && status < 300
	if !found {
		resp = unpaywallResponse{}
	}
	s.remember(key, found, found && pick(resp) != "", resp)
	return resp, found, nil
}

// unpaywallLinkURL is the URL a linked-url attachment may use: Unpaywall
// data becomes a Zotero linked-url attachment, so only HTTPS public URLs are
// accepted.
func unpaywallLinkURL(resp unpaywallResponse) string {
	for _, candidate := range []string{resp.BestOA.URLForPDF, resp.BestOA.URL} {
		if candidate == "" || validateExternalHTTPURL(candidate, true) != nil {
			continue
		}
		// Without a PDF address, "url" is often the landing page, which must
		// not be attached as a PDF.
		if parsed, err := url.Parse(candidate); candidate == resp.BestOA.URLForPDF || err == nil && pdfURLPathRE.MatchString(parsed.Path) {
			return candidate
		}
	}
	return ""
}

var pdfURLPathRE = regexp.MustCompile(`(?i)(?:\.pdf$|/pdf(?:/|$))`)

// unpaywallDownloadURL is the URL a linked-file download may start from;
// the downloader applies its own guards.
func unpaywallDownloadURL(resp unpaywallResponse) string {
	for _, candidate := range []string{resp.BestOA.URLForPDF, resp.BestOA.URL} {
		parsed, err := url.Parse(strings.TrimSpace(candidate))
		if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != "" {
			return candidate
		}
	}
	return ""
}

// resolvePDFViaUnpaywall returns the best open-access PDF URL for a DOI.
func resolvePDFViaUnpaywall(ctx context.Context, s *enrichSession, doi, email string) (string, bool, error) {
	resp, found, err := lookupUnpaywall(ctx, s, doi, email, "linked-url", unpaywallLinkURL)
	if err != nil || !found {
		return "", false, err
	}
	link := unpaywallLinkURL(resp)
	return link, link != "", nil
}

func resolveDownloadPDFViaUnpaywall(ctx context.Context, s *enrichSession, doi, email string) (string, bool, error) {
	resp, found, err := lookupUnpaywall(ctx, s, doi, email, "linked-file", unpaywallDownloadURL)
	if err != nil || !found {
		return "", false, err
	}
	link := unpaywallDownloadURL(resp)
	return link, link != "", nil
}

// --- Semantic Scholar (fallback for DOI + abstract). ---

type semanticScholarPaper struct {
	Title       string `json:"title"`
	ExternalIDs struct {
		DOI   string `json:"DOI"`
		ArXiv string `json:"ArXiv"`
	} `json:"externalIds"`
	Abstract         string                  `json:"abstract"`
	Year             int                     `json:"year"`
	Authors          []semanticScholarAuthor `json:"authors"`
	PublicationTypes []string                `json:"publicationTypes"`
}

type semanticScholarAuthor struct {
	Name string `json:"name"`
}

type semanticScholarSearchResponse struct {
	Data []semanticScholarPaper `json:"data"`
}

// Semantic Scholar title-search DOI fallback, matched under the same rule as
// CrossRef/OpenAlex.
func resolveDOIViaSemanticScholar(ctx context.Context, s *enrichSession, data map[string]any) (enrichDOIMatch, error) {
	title := stringFromMap(data, "title")
	if title == "" {
		return enrichDOIMatch{Outcome: enrichOutcomeNotFound, Provider: "Semantic Scholar"}, nil
	}
	u := enrichSemanticScholarBase + "/paper/search?fields=title,externalIds,year,authors,publicationTypes&limit=5&query=" + url.QueryEscape(semanticScholarQuery(title))
	key := enrichQueryKey(providerSemanticScholar, "doi-search", u)
	var candidates []enrichCandidate
	if _, hit := s.cached(providerSemanticScholar, key, &candidates); !hit {
		var resp semanticScholarSearchResponse
		status, err := s.fetchJSON(ctx, providerSemanticScholar, "DOI search", u, &resp)
		if err != nil {
			return enrichDOIMatch{}, err
		}
		if status >= 200 && status < 300 {
			candidates = semanticScholarCandidates(resp.Data)
		}
		s.remember(key, true, enrichHasTitleMatch(data, candidates), candidates)
	}
	return matchEnrichCandidates(data, "Semantic Scholar", candidates, s.match), nil
}

// semanticScholarQuery replaces dashes by spaces: the API documents that a
// hyphenated term matches nothing.
func semanticScholarQuery(title string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Pd, r) {
			return ' '
		}
		return r
	}, title)
}

func semanticScholarCandidates(papers []semanticScholarPaper) []enrichCandidate {
	candidates := make([]enrichCandidate, 0, len(papers))
	for _, paper := range papers {
		if paper.Title == "" || paper.ExternalIDs.DOI == "" {
			continue
		}
		doi := normalizeDOI(paper.ExternalIDs.DOI)
		workType, label := semanticScholarWorkType(paper)
		c := enrichCandidate{DOI: doi, Title: paper.Title, Year: paper.Year, WorkType: enrichDOIWorkType(doi, workType), RawType: label}
		if len(paper.Authors) > 0 {
			c.AuthorName = paper.Authors[0].Name
		}
		candidates = append(candidates, c)
	}
	return candidates
}

// Semantic Scholar DOI lookup fallback for abstracts.
func resolveAbstractViaSemanticScholar(ctx context.Context, s *enrichSession, doi string) (string, bool, error) {
	u := enrichSemanticScholarBase + "/paper/DOI:" + url.PathEscape(doi) + "?fields=abstract"
	key := enrichQueryKey(providerSemanticScholar, "abstract", u)
	var resp semanticScholarPaper
	found, hit := s.cached(providerSemanticScholar, key, &resp)
	if !hit {
		status, err := s.fetchJSON(ctx, providerSemanticScholar, "abstract lookup", u, &resp)
		if err != nil {
			return "", false, err
		}
		found = status >= 200 && status < 300
		if !found {
			resp = semanticScholarPaper{}
		}
		s.remember(key, found, found && strings.TrimSpace(resp.Abstract) != "", semanticScholarPaper{Abstract: resp.Abstract})
	}
	if !found {
		return "", false, nil
	}
	abstract := strings.TrimSpace(resp.Abstract)
	if abstract == "" {
		return "", false, nil
	}
	return abstract, true, nil
}

// OpenCitations registration probe for DOI validation mode. An answer is
// (registered, nil): an empty result is OpenCitations saying it holds no record
// of the DOI. Anything that is not an answer (transport failure, non-2xx, an
// undecodable or null body) is an error, never a "not registered" verdict, so
// the caller can report the check as incomplete.
func resolveDOIRegisteredViaOpenCitations(ctx context.Context, s *enrichSession, doi string) (bool, error) {
	var resp []map[string]any
	status, err := s.fetchJSON(ctx, enrichProviderOpenCitations, "registration lookup", enrichOpenCitationsBase+"/metadata/"+url.PathEscape(doi), &resp)
	if err != nil {
		return false, err
	}
	if status < 200 || status >= 300 {
		return false, fmt.Errorf("OpenCitations: %w", &httpStatusError{Code: status})
	}
	if resp == nil {
		return false, errors.New("OpenCitations: response body was null, not a list")
	}
	return len(resp) > 0, nil
}

// --- OpenAlex (fallback for DOI + abstract; OA PDFs stay on Unpaywall, whose
// data OpenAlex merely re-serves). ---

type openAlexWork struct {
	ID                    string               `json:"id"`
	DOI                   string               `json:"doi"`
	Title                 string               `json:"title"`
	PublicationYear       int                  `json:"publication_year,omitempty"`
	Type                  string               `json:"type,omitempty"`
	TypeCrossref          string               `json:"type_crossref,omitempty"`
	AbstractInvertedIndex map[string][]int     `json:"abstract_inverted_index"`
	Authorships           []openAlexAuthorship `json:"authorships"`
	Concepts              []openAlexConcept    `json:"concepts"`
}

// openAlexConcept is one subject term OpenAlex assigns to a work, with the
// confidence it assigns to that term.
type openAlexConcept struct {
	DisplayName string  `json:"display_name"`
	Score       float64 `json:"score"`
}

type openAlexAuthorship struct {
	Author openAlexAuthor `json:"author"`
}

type openAlexAuthor struct {
	DisplayName string `json:"display_name"`
	ORCID       string `json:"orcid"`
}

type openAlexSearchResponse struct {
	Meta    openAlexMeta   `json:"meta"`
	Results []openAlexWork `json:"results"`
}

// openAlexMeta is the envelope of a /works answer. TimedOut marks a slow
// search that OpenAlex ended early: HTTP 200 with incomplete results.
type openAlexMeta struct {
	NextCursor string `json:"next_cursor"`
	TimedOut   bool   `json:"timed_out"`
}

func openAlexWorksURL(filter, email string) string {
	v := url.Values{"filter": {filter}, "per_page": {"5"}}
	if email != "" {
		v.Set("mailto", email) // OpenAlex "polite pool"
	}
	return enrichOpenAlexBase + "/works?" + v.Encode()
}

// openAlexNextFilterRE matches a comma that OpenAlex would read as the start
// of another filter (",type:") inside a search value.
var openAlexNextFilterRE = regexp.MustCompile(`,([A-Za-z_][A-Za-z0-9_.]*:)`)

var openAlexOperatorRE = regexp.MustCompile(`\b(?:AND|OR|NOT)\b`)

// openAlexTitleFilter and openAlexDOIFilter build one filter value as
// https://help.openalex.org/api/filtering/ documents it ("Commas inside a
// value"). The URL encoding is openAlexWorksURL's alone. A search filter keeps
// a comma as text unless a filter name follows it at once, so that one gets a
// space; any other value holding a comma goes in double quotes.
func openAlexTitleFilter(title string) string {
	// "|" separates alternatives and capital AND, OR and NOT are operators.
	title = openAlexOperatorRE.ReplaceAllStringFunc(strings.ReplaceAll(title, "|", " "), strings.ToLower)
	return "title.search:" + openAlexNextFilterRE.ReplaceAllString(title, ", $1")
}

func openAlexDOIFilter(doi string) string {
	doi = strings.ToLower(doi)
	if strings.Contains(doi, ",") {
		doi = `"` + doi + `"`
	}
	return "doi:" + doi
}

// resolveDOIViaOpenAlex searches OpenAlex by title and matches the hits under
// the same rule as the CrossRef resolver.
func resolveDOIViaOpenAlex(ctx context.Context, s *enrichSession, data map[string]any, email string) (enrichDOIMatch, error) {
	title := stringFromMap(data, "title")
	if title == "" {
		return enrichDOIMatch{Outcome: enrichOutcomeNotFound, Provider: "OpenAlex"}, nil
	}
	u := openAlexWorksURL(openAlexTitleFilter(title), email)
	key := enrichQueryKey(providerOpenAlex, "doi-search", u)
	var candidates []enrichCandidate
	if _, hit := s.cached(providerOpenAlex, key, &candidates); !hit {
		var resp openAlexSearchResponse
		status, err := s.fetchJSON(ctx, providerOpenAlex, "DOI search", u, &resp)
		if err != nil {
			return enrichDOIMatch{}, err
		}
		if status >= 200 && status < 300 {
			candidates = openAlexCandidates(resp.Results)
		}
		if resp.Meta.TimedOut && !enrichHasTitleMatch(data, candidates) {
			return enrichDOIMatch{}, s.provider(providerOpenAlex).lookupErr(0, errors.New("DOI search: OpenAlex ended the search early, so its answer is incomplete"))
		}
		s.remember(key, true, enrichHasTitleMatch(data, candidates), candidates)
	}
	return matchEnrichCandidates(data, "OpenAlex", candidates, s.match), nil
}

func openAlexCandidates(works []openAlexWork) []enrichCandidate {
	candidates := make([]enrichCandidate, 0, len(works))
	for _, w := range works {
		if w.DOI == "" || w.Title == "" {
			continue
		}
		doi := normalizeDOI(w.DOI)
		workType, label := openAlexWorkType(w)
		c := enrichCandidate{DOI: doi, Title: w.Title, Year: w.PublicationYear, WorkType: enrichDOIWorkType(doi, workType), RawType: label}
		if len(w.Authorships) > 0 {
			c.AuthorName = w.Authorships[0].Author.DisplayName
		}
		candidates = append(candidates, c)
	}
	return candidates
}

// A direct lookup may omit its DOI, but an explicit contradiction must
// never supply metadata, including from a previously cached response.
func enrichWorkDOIAgrees(requested, returned string) bool {
	return returned == "" || strings.EqualFold(normalizeDOI(returned), normalizeDOI(requested))
}

// lookupOpenAlexWork fetches OpenAlex's work for a DOI. field names what the
// caller reads and has whether a work carries it, which decides the cache
// lifetime (a work without the field is a negative answer for that field).
func lookupOpenAlexWork(ctx context.Context, s *enrichSession, doi, email, field string, has func(openAlexWork) bool) (openAlexWork, bool, error) {
	u := openAlexWorksURL(openAlexDOIFilter(doi), email)
	key := enrichQueryKey(providerOpenAlex, "work/"+field, u)
	var work openAlexWork
	if found, hit := s.cached(providerOpenAlex, key, &work); hit && enrichWorkDOIAgrees(doi, work.DOI) {
		return work, found, nil
	}
	var resp openAlexSearchResponse
	status, err := s.fetchJSON(ctx, providerOpenAlex, "work lookup", u, &resp)
	if err != nil {
		return openAlexWork{}, false, err
	}
	found := status >= 200 && status < 300 && len(resp.Results) > 0
	if found {
		i := slices.IndexFunc(resp.Results, func(candidate openAlexWork) bool {
			return (len(resp.Results) == 1 || candidate.DOI != "") && enrichWorkDOIAgrees(doi, candidate.DOI)
		})
		if i < 0 {
			return openAlexWork{}, false, s.provider(providerOpenAlex).lookupErr(0, errors.New("work lookup returned no matching DOI"))
		}
		match := resp.Results[i]
		work = openAlexWork{ID: match.ID, DOI: match.DOI, Title: match.Title, AbstractInvertedIndex: match.AbstractInvertedIndex, Concepts: match.Concepts}
	} else {
		work = openAlexWork{}
	}
	s.remember(key, found, found && has(work), work)
	return work, found, nil
}

// resolveAbstractViaOpenAlex fetches a work by DOI and reconstructs its abstract
// from OpenAlex's inverted index.
func resolveAbstractViaOpenAlex(ctx context.Context, s *enrichSession, doi, email string) (string, bool, error) {
	work, found, err := lookupOpenAlexWork(ctx, s, doi, email, "abstract", func(w openAlexWork) bool { return reconstructAbstract(w.AbstractInvertedIndex) != "" })
	if err != nil || !found {
		return "", false, err
	}
	abstract := reconstructAbstract(work.AbstractInvertedIndex)
	if abstract == "" {
		return "", false, nil
	}
	return abstract, true, nil
}

const (
	// OpenAlex scores every concept it assigns, including weak ones. A low
	// threshold turns a facetable subject list into noise, and these tags are
	// written into the operator's library, so the bar is deliberately high.
	minOpenAlexConceptScore = 0.5
	// Zotero shows tags inline on the item; a long tail buries the operator's
	// own tags. Keep the strongest handful.
	maxEnrichSubjectTags = 6
	// Tags are namespaced so a managed subject term stays distinguishable
	// from a tag the operator typed, and so removing them again is a single
	// selectable prefix.
	enrichSubjectTagPrefix = "concept/"
)

// resolveSubjectsViaOpenAlex returns namespaced subject tags for a DOI, keeping
// only concepts OpenAlex is confident about, strongest first.
func resolveSubjectsViaOpenAlex(ctx context.Context, s *enrichSession, doi, email string) ([]string, bool, error) {
	work, found, err := lookupOpenAlexWork(ctx, s, doi, email, "subjects", func(w openAlexWork) bool { return len(openAlexSubjectTags(w.Concepts)) > 0 })
	if err != nil || !found {
		return nil, false, err
	}
	tags := openAlexSubjectTags(work.Concepts)
	if len(tags) == 0 {
		return nil, false, nil
	}
	return tags, true, nil
}

func openAlexSubjectTags(all []openAlexConcept) []string {
	concepts := append([]openAlexConcept(nil), all...)
	// OpenAlex documents no ordering guarantee, and the cap keeps only the
	// leading entries, so sort before truncating or the cap would drop
	// stronger terms in favour of whatever arrived first.
	sort.SliceStable(concepts, func(i, j int) bool { return concepts[i].Score > concepts[j].Score })
	tags := make([]string, 0, maxEnrichSubjectTags)
	seen := make(map[string]bool, maxEnrichSubjectTags)
	for _, concept := range concepts {
		if concept.Score < minOpenAlexConceptScore {
			continue
		}
		name := strings.TrimSpace(concept.DisplayName)
		if name == "" {
			continue
		}
		tag := enrichSubjectTagPrefix + name
		if seen[tag] {
			continue
		}
		seen[tag] = true
		tags = append(tags, tag)
		if len(tags) == maxEnrichSubjectTags {
			break
		}
	}
	return tags
}

const (
	maxOpenAlexAbstractPosition = 50000
	maxOpenAlexAbstractPairs    = maxOpenAlexAbstractPosition + 1
)

// reconstructAbstract turns OpenAlex's {word: [positions]} inverted index back
// into running text.
func reconstructAbstract(idx map[string][]int) string {
	maxPos := -1
	pairs := 0
	for _, positions := range idx {
		for _, p := range positions {
			pairs++
			if pairs > maxOpenAlexAbstractPairs || p > maxOpenAlexAbstractPosition {
				return ""
			}
			if p < 0 {
				continue
			}
			if p > maxPos {
				maxPos = p
			}
		}
	}
	if maxPos < 0 {
		return ""
	}
	words := make([]string, maxPos+1)
	for word, positions := range idx {
		for _, p := range positions {
			if p >= 0 && p <= maxPos {
				words[p] = word
			}
		}
	}
	var b strings.Builder
	for _, w := range words {
		if w == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(w)
	}
	return strings.TrimSpace(b.String())
}

// httpStatusError is the typed error for a provider's non-2xx answer, kept
// typed so a caller can tell a missing record (404) from a provider failure by
// Code. Body is the provider's bounded reply text, for display only: it is
// untrusted and must never be matched to decide an outcome.
type httpStatusError struct {
	Code int
	Body string
}

func (e *httpStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("HTTP %d", e.Code)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Code, e.Body)
}

// getJSON performs a GET and decodes a JSON body, treating non-2xx as an error.
func getJSON(ctx context.Context, httpClient *http.Client, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "zotio/1.0.0")
	resp, err := sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &httpStatusError{Code: resp.StatusCode}
	}
	// Cap provider JSON bodies
	// before decoding so a hostile CrossRef/Unpaywall/OpenAlex-compatible server
	// cannot stream unbounded data into the enrichment process.
	limited := &io.LimitedReader{R: resp.Body, N: maxEnrichProviderResponseBytes + 1}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return err
	}
	if limited.N <= 0 {
		return fmt.Errorf("provider response exceeded %d bytes", maxEnrichProviderResponseBytes)
	}
	return nil
}

// --- small helpers ---

func enrichItemFields(raw json.RawMessage) (version any, data map[string]any) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return nil, map[string]any{}
	}
	version = obj["version"]
	if inner, ok := obj["data"].(map[string]any); ok {
		return version, inner
	}
	return version, obj
}

func stringFromMap(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func firstCreatorFamily(data map[string]any) string {
	creators, ok := data["creators"].([]any)
	if !ok {
		return ""
	}
	for _, c := range creators {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if last := stringFromMap(cm, "lastName"); last != "" {
			return last
		}
		if name := stringFromMap(cm, "name"); name != "" {
			return name
		}
	}
	return ""
}

func normalizeTitleForMatch(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(enrichPlainTitle(title)) {
		// Keep any Unicode letter or number so CJK/Cyrillic/Arabic titles
		// normalize to meaningful content instead of the empty string.
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripJATS(s string) string {
	if s == "" {
		return ""
	}
	cleaned := jatsTagRE.ReplaceAllString(s, " ")
	cleaned = html.UnescapeString(cleaned)
	return strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
}

func enrichUnpaywallEmail() string {
	return strings.TrimSpace(os.Getenv("UNPAYWALL_EMAIL"))
}
