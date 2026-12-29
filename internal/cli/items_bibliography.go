// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

// Web API limits: itemKey names at most 50 items, and format=bib renders at
// most 150 and cannot be paged.
const (
	bibliographyChunkSize = 50
	bibliographyBibLimit  = 150
)

// Keep selection and rendering on one library version. In particular a
// scope-wide bib request repeats the filter, not the selected keys, so even
// an unchanged count need not mean it rendered the same works.
type bibliographyReader struct {
	client        *client.Client
	flags         *rootFlags
	pin           exportCheckpoint
	versionPinned bool
}

func (r *bibliographyReader) read(path string, params map[string]string, start int) (json.RawMessage, string, error) {
	data, headers, err := r.client.GetWithResponseHeadersContext(r.client.Context(), path, params)
	if err != nil {
		return nil, "", classifyAPIError(err, r.flags)
	}
	if headers.Get("Last-Modified-Version") != "" {
		if err := pinExportVersion(&r.pin, &r.versionPinned, path, start, headers, "rerun items bibliography"); err != nil {
			return nil, "", err
		}
	}
	return data, headers.Get("Total-Results"), nil
}

// Rendered text has no item identities to check. Hold it to the count from
// selection when the Web API reports one, including on the final batch.
func (r *bibliographyReader) render(path string, params map[string]string, count int) (json.RawMessage, error) {
	data, header, err := r.read(path, params, 0)
	if err != nil {
		return nil, err
	}
	total, present, err := parseTotalResults(header)
	if err != nil {
		return nil, apiErr(err)
	}
	if present && total != count {
		return nil, apiErr(fmt.Errorf("nothing rendered: the Zotero Web API reports %d items for a bibliography request for %d", total, count))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, apiErr(fmt.Errorf("empty bibliography response for %d selected items", count))
	}
	return data, nil
}

type bibliographyReport struct {
	Style        string `json:"style,omitempty"`
	Count        int    `json:"count"`
	Bibliography string `json:"bibliography"`
	Format       string `json:"format,omitempty"`
}

// bibliographySelection is the selected items in scope order. CiteKeys and
// ItemTypes are nil until the item records have been read from the Web API.
type bibliographySelection struct {
	Keys      []string
	CiteKeys  map[string]string
	ItemTypes map[string]string
	// Feed is the one request that renders the whole selection, for scopes
	// the Web API can list itself; nil for key-only selections.
	Feed *bibliographyFeed
}

type bibliographyFeed struct {
	path   string
	params map[string]string
}

type bibliographyCiteKeyError struct {
	Missing    []string
	Duplicates []string
}

func (e *bibliographyCiteKeyError) Error() string {
	parts := make([]string, 0, 2)
	if len(e.Missing) > 0 {
		parts = append(parts, fmt.Sprintf("%d item(s) have no Better BibTeX citation key: %s", len(e.Missing), summarizeBibliographyValues(e.Missing)))
	}
	if len(e.Duplicates) > 0 {
		parts = append(parts, fmt.Sprintf("%d citation key(s) are duplicated: %s", len(e.Duplicates), summarizeBibliographyValues(e.Duplicates)))
	}
	return strings.Join(parts, "; ")
}

func summarizeBibliographyValues(values []string) string {
	const maxValues = 10
	if len(values) <= maxValues {
		return strings.Join(values, ", ")
	}
	return strings.Join(values[:maxValues], ", ") + fmt.Sprintf(", and %d more", len(values)-maxValues)
}

func newItemsBibliographyCmd(flags *rootFlags) *cobra.Command {
	var flagScope string
	var flagManuscripts []string
	var flagFollowIncludes bool
	var flagStyle string
	var flagFormat string

	cmd := &cobra.Command{
		Use:   "bibliography",
		Short: "Render or export a bibliography for a scoped item selection",
		Long: `Render or export a bibliography for items selected with the shared scope grammar.

The default bib format uses Zotero's Web API CSL renderer, so named styles such
as apa, chicago, mla, nature, and journal-specific CSL IDs are honored.
Machine-readable csljson, bibtex, biblatex, and ris formats use Zotero's export
translators. CSL-JSON ids are rewritten to unique Better BibTeX citation keys
so Pandoc and Quarto citations resolve against the output.

The Web API limits itemKey batches, so large scopes are fetched in stable
50-key chunks and merged in scope order. A bib bibliography is never merged,
because the style sorts and numbers within one request: beyond 50 entries a
library, collection, tag, or query scope renders in one request of up to 150
items, and other selections fail. Notes and attachments are not
entries and are not counted. When the Web API does not return a selected item
(missing, trashed, or not yet synced to zotero.org), the command fails and
renders nothing.

--manuscript selects the items a manuscript cites instead of a scope. It reads
.tex, .md, .markdown, and .qmd files with the items bibcheck parser and
resolves each citation key against the synced Better BibTeX keys. It also reads
Zotero Word (.docx) and LibreOffice (.odt) files: each Zotero citation field
names its items by Zotero URI, and an item that is not in the targeted library
(missing, deleted, trashed, or from another library) counts as unknown. Items appear
once, in first-citation order across the files. --follow-includes also reads
.tex files pulled in by \input{PATH} and \include{PATH}, at each include's
position in the text. BibTeX, BibLaTeX, RIS, and CSL-JSON exports preserve
that order. The bib format follows the selected CSL style's sorting rules.
When any citation key is unknown or ambiguous, or an include is missing or
cyclic, nothing is rendered: the command names each problem with its file
and line and exits 11.`,
		Example: `  zotio items bibliography --scope collection:ABCD2345 --style apa
  zotio items bibliography --scope tag:to-submit --format csljson
  zotio items bibliography --scope collection:ABCD2345 --format bibtex
  zotio items bibliography --scope item:ABCD2345 --json
  zotio items bibliography --manuscript paper.tex --format biblatex
  zotio items bibliography --manuscript thesis.tex --follow-includes --format bibtex
  zotio items bibliography --manuscript intro.md --manuscript methods.md --format csljson`,
		Annotations: map[string]string{"zotio:endpoint": "items.list", "zotio:method": "GET", "zotio:path": "/items", "mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usageErr(fmt.Errorf("items bibliography takes no positional arguments"))
			}
			format, err := normalizeBibliographyFormat(flagFormat)
			if err != nil {
				return err
			}
			if format != "bib" && strings.TrimSpace(flagStyle) != "" {
				return usageErr(fmt.Errorf("--style applies only to --format bib"))
			}
			if len(flagManuscripts) > 0 && cmd.Flags().Changed("scope") {
				return usageErr(fmt.Errorf("--manuscript and --scope are mutually exclusive"))
			}
			if flagFollowIncludes && len(flagManuscripts) == 0 {
				return usageErr(fmt.Errorf("--follow-includes requires --manuscript"))
			}

			if err := requireLiveOnlySource(flags, cmd.CommandPath(), "the Zotero Web API"); err != nil {
				return err
			}

			wc, err := webAPIReadClient(cmd, flags, "items bibliography")
			if err != nil {
				return err
			}

			reader := &bibliographyReader{client: wc, flags: flags}
			var selection bibliographySelection
			if len(flagManuscripts) > 0 {
				keys, err := bibliographyManuscriptKeys(cmd, flags, flagManuscripts, flagFollowIncludes)
				if err != nil {
					return err
				}
				selection = bibliographySelection{Keys: keys}
			} else {
				spec, err := parseScopeSpec(flagScope)
				if err == nil {
					err = validateScopeKeys(spec)
				}
				if err != nil {
					return err
				}
				switch spec.Type {
				case "saved-search":
					// Zotero evaluates the search on the desktop local API; the
					// resolved keys then render through the Web API like item:KEY.
					// The saved-search arm never reads the store, so none is opened.
					resolved, err := resolveScopeLive(cmd.Context(), flags, localQueryStore{}, spec)
					if err != nil {
						return err
					}
					if resolved.Precondition != "" {
						return scopePreconditionErr(cmd.Context(), cmd.OutOrStdout(), flags, "items bibliography", resolved)
					}
					selection = bibliographySelection{Keys: resolved.Keys}
				case scopeTypeIntersection:
					// An intersection resolves to an exact key set against the
					// synced store (a saved-search arm runs live), then renders
					// through the Web API like item:KEY.
					rawDB, err := openStoreForRead(cmd.Context(), "zotio")
					if err != nil {
						return fmt.Errorf("opening local database: %w", err)
					}
					if rawDB == nil {
						return errUnsyncedStoreFor(cmd, flags)
					}
					defer rawDB.Close()
					resolved, err := resolveScopeLive(cmd.Context(), flags, localQueryStore{Store: rawDB}, spec)
					if err != nil {
						return err
					}
					if resolved.Precondition != "" {
						return scopePreconditionErr(cmd.Context(), cmd.OutOrStdout(), flags, "items bibliography", resolved)
					}
					selection = bibliographySelection{Keys: resolved.Keys}
				default:
					selection, err = bibliographyScopeSelection(reader, spec)
					if err != nil {
						return err
					}
				}
			}

			// Key-only selections read their records first: Zotero silently
			// drops keys it does not have, and notes and attachments are not
			// bibliography entries.
			if selection.ItemTypes == nil {
				selection, err = fetchBibliographySelection(reader, selection.Keys)
				if err != nil {
					return err
				}
			}
			renderKeys := citeableBibliographyKeys(selection)
			if format == "csljson" {
				if err := checkBibliographyCiteKeys(renderKeys, selection.CiteKeys); err != nil {
					var keyErr *bibliographyCiteKeyError
					if errors.As(err, &keyErr) {
						preconditionOut := cmd.OutOrStdout()
						if flags.quiet {
							preconditionOut = nil
						}
						return emitPreconditionUnmetWithRemediation(
							preconditionOut,
							flags,
							"items bibliography",
							preconditionBetterBibTeX,
							"CSL-JSON export: "+keyErr.Error(),
							[]string{
								"Run 'zotio library health --for citation' and fix every citekey_missing or citekey_conflict finding.",
								"Pin dynamic Better BibTeX citation keys when they are not present in Zotero's synced item data.",
								"Retry the bibliography export after Zotero syncs the corrected items.",
							},
						)
					}
					return err
				}
			}

			var bibliography json.RawMessage
			// A style sorts and numbers only within one request, so more keys
			// than one itemKey batch must not be rendered in pieces.
			if format == "bib" && len(renderKeys) > bibliographyChunkSize {
				bibliography, err = renderBibliographyFeed(reader, selection.Feed, len(renderKeys), flagStyle)
			} else {
				bibliography, err = renderedBibliography(reader, renderKeys, format, flagStyle, selection.CiteKeys, len(flagManuscripts) > 0)
			}
			if err != nil {
				return err
			}
			if format == "csljson" {
				if flags.quiet {
					return nil
				}
				// The format is already a complete machine-readable artifact.
				// Do not apply --agent compacting or table rendering to it.
				return printOutput(cmd.OutOrStdout(), bibliography, true)
			}

			text := string(bibliography)
			if flags.asJSON || flags.csv || flags.selectFields != "" {
				report := bibliographyReport{Count: len(renderKeys), Bibliography: text}
				if format == "bib" {
					report.Style = bibliographyStyleLabel(flagStyle)
				} else {
					report.Format = format
				}
				return printJSONFiltered(cmd.OutOrStdout(), report, flags)
			}
			return printRawTextOutput(cmd, flags, text)
		},
	}
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultLibrary, scopeFlagUsage)
	cmd.Flags().StringArrayVar(&flagManuscripts, "manuscript", nil, "Select the items cited in this .tex, .md, .markdown, .qmd, .docx, or .odt file instead of --scope (repeatable); an unknown or ambiguous citation key exits 11")
	cmd.Flags().BoolVar(&flagFollowIncludes, "follow-includes", false, "With --manuscript, also read .tex files pulled in by \\input{PATH} and \\include{PATH}, resolved from the named file's directory; a missing include or a cycle exits 11")
	cmd.Flags().StringVar(&flagStyle, "style", "", "CSL style ID for --format bib (default uses Zotero's default bibliography style)")
	cmd.Flags().StringVar(&flagFormat, "format", "bib", "Output format: bib, csljson, bibtex, biblatex, or ris")

	return cmd
}

// bibliographyManuscriptKeys resolves the manuscripts' citation keys to item
// keys against the synced Better BibTeX keys. Any unknown or ambiguous key is
// a gate failure, so no partial bibliography is ever rendered.
func bibliographyManuscriptKeys(cmd *cobra.Command, flags *rootFlags, paths []string, followIncludes bool) ([]string, error) {
	occurrences, includeFindings, err := parseManuscriptFiles(paths, followIncludes)
	if err != nil {
		return nil, err
	}
	if len(includeFindings) > 0 {
		problems := make([]string, 0, len(includeFindings))
		for _, f := range includeFindings {
			problems = append(problems, fmt.Sprintf("%v: %s", f.Evidence["file_line"], f.Title))
		}
		return nil, gateErr(fmt.Errorf("no bibliography written: %d include error(s): %s", len(problems), strings.Join(problems, "; ")))
	}
	rawDB, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return nil, fmt.Errorf("opening local database: %w", err)
	}
	if rawDB == nil {
		out := cmd.OutOrStdout()
		if flags.quiet {
			out = nil
		}
		return nil, emitPreconditionUnmetWithRemediation(out, flags, "items bibliography", preconditionSyncedStore,
			"--manuscript resolves citation keys against the synced local store, which does not exist",
			remediationFor(cmd.Context(), flags, preconditionSyncedStore))
	}
	defer rawDB.Close()
	items, err := loadCitekeyItemsContext(cmd.Context(), localQueryStore{rawDB})
	if err != nil {
		return nil, err
	}
	resolution := resolveManuscriptCitations(occurrences, items)
	if len(resolution.Unresolved) > 0 {
		problems := make([]string, 0, len(resolution.Unresolved))
		for _, u := range resolution.Unresolved {
			problem := fmt.Sprintf("%s: %s citation key %q", bibcheckLocationString(u.Location), u.Key.Status, u.Key.CiteKey)
			if len(u.Key.Matches) > 0 {
				matches := make([]string, 0, len(u.Key.Matches))
				for _, m := range u.Key.Matches {
					matches = append(matches, m.ItemKey)
				}
				problem += " (items " + strings.Join(matches, ", ") + ")"
			}
			problems = append(problems, problem)
		}
		return nil, gateErr(fmt.Errorf("no bibliography written: %d manuscript citation key(s) do not resolve to one item: %s", len(problems), strings.Join(problems, "; ")))
	}
	return resolution.ItemKeys, nil
}

func webAPIReadClient(cmd *cobra.Command, flags *rootFlags, capability string) (*client.Client, error) {
	c, err := flags.newWebReadClient(cmd.Context())
	if errors.Is(err, errWebAPIKeyRequired) {
		return nil, webAPIKeyPrecondition(cmd, flags, capability)
	}
	return c, err
}

func webAPIKeyPrecondition(cmd *cobra.Command, flags *rootFlags, capability string) error {
	remediation := []string{
		"Export ZOTERO_API_KEY with a Zotero Web API key that can read the target library.",
		"Or save one with: printf %s \"$ZOTERO_API_KEY\" | zotio auth set-token --stdin",
	}
	detail := fmt.Sprintf("%s requires the %s precondition for server-side CSL rendering", capability, preconditionWebAPIKey)
	message := fmt.Sprintf("%s; %s", detail, remediation[0])
	if flags != nil && flags.asJSON {
		// The envelope keeps its historical `title` field beside the shared
		// precondition fields, plus code and message.
		if !flags.quiet {
			_ = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
				"kind":                    preconditionUnmetKind,
				"code":                    9,
				"message":                 message,
				"capability":              capability,
				"precondition":            preconditionWebAPIKey,
				"title":                   "Zotero Web API key required",
				"detail":                  detail,
				"remediation":             remediation,
				"retry_after_remediation": true,
			})
		}
		return markRendered(&cliError{code: 9, err: errors.New(message), kind: preconditionUnmetKind})
	}
	return preconditionErr(errors.New(message))
}

func bibliographyStyleLabel(style string) string {
	style = strings.TrimSpace(style)
	if style == "" {
		return "default"
	}
	return style
}

// printRawTextOutput prints text as it is. Only a terminal gets it without the
// control characters that library text could use to drive it.
func printRawTextOutput(cmd *cobra.Command, flags *rootFlags, text string) error {
	if flags != nil && flags.quiet {
		return nil
	}
	out := cmd.OutOrStdout()
	if isTerminal(out) {
		text = sanitizeErrorForTerminal(normalizeNewlines(text))
	}
	_, err := fmt.Fprint(out, text)
	return err
}

func normalizeBibliographyFormat(format string) (string, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "bib"
	}
	switch format {
	case "bib", "csljson", "bibtex", "biblatex", "ris":
		return format, nil
	default:
		return "", usageErr(fmt.Errorf("invalid --format %q: must be bib, csljson, bibtex, biblatex, or ris", format))
	}
}

func bibliographyScopeSelection(c *bibliographyReader, spec scopeSpec) (bibliographySelection, error) {
	switch spec.Type {
	case "item":
		return bibliographySelection{Keys: []string{spec.Value}}, nil
	}

	path, params, err := bibliographyScopePath(spec)
	if err != nil {
		return bibliographySelection{}, err
	}
	selection := bibliographySelection{
		Keys:      make([]string, 0),
		CiteKeys:  make(map[string]string),
		ItemTypes: make(map[string]string),
	}
	var totals pageTotals
	for start := 0; ; {
		pageParams := cloneStringMap(params)
		pageParams["format"] = "json"
		pageParams["limit"] = strconv.Itoa(zoteroPageMax)
		if start > 0 {
			pageParams["start"] = strconv.Itoa(start)
		}
		data, total, err := c.read(path, pageParams, start)
		if err != nil {
			return bibliographySelection{}, err
		}
		page, err := decodeBibliographySelection(data)
		if err != nil {
			return bibliographySelection{}, err
		}
		if err := totals.observe(total, start, len(page.Keys)); err != nil {
			return bibliographySelection{}, apiErr(fmt.Errorf("reading bibliography scope: %w", err))
		}
		for _, key := range page.Keys {
			if _, seen := selection.ItemTypes[key]; seen {
				return bibliographySelection{}, preconditionErr(fmt.Errorf("bibliography scope repeated item %s at start %d; the listing changed or ignored start", key, start))
			}
			selection.Keys = append(selection.Keys, key)
			selection.CiteKeys[key] = page.CiteKeys[key]
			selection.ItemTypes[key] = page.ItemTypes[key]
		}
		start += len(page.Keys)
		if len(page.Keys) < zoteroPageMax || (totals.known && start == totals.total) {
			if err := totals.finish(start); err != nil {
				return bibliographySelection{}, apiErr(fmt.Errorf("reading bibliography scope: %w", err))
			}
			break
		}
	}
	selection.Feed = &bibliographyFeed{path: path, params: params}
	return selection, nil
}

var tagOrOperatorRE = regexp.MustCompile(`\s\|\|\s`)

// tagFilterQuery returns a value for the /items `tag` filter that matches the
// one tag name on the desktop API and the mirror, which split on every "||". A
// leading "-" means NOT and has an escape; "||" has none.
func tagFilterQuery(name string) (string, error) {
	if strings.Contains(name, "||") {
		return "", usageErr(fmt.Errorf("tag %q contains '||', which the tag filter of Zotero desktop and of the local mirror reads as OR", name))
	}
	return zoteroLiteralTagQuery(name), nil
}

func bibliographyScopePath(spec scopeSpec) (string, map[string]string, error) {
	switch spec.Type {
	case "library":
		return "/items", map[string]string{}, nil
	case "collection":
		return "/collections/" + url.PathEscape(spec.Value) + "/items", map[string]string{}, nil
	case "tag":
		// This read always uses the Web API, where "||" is the OR operator only
		// with spaces around it.
		if tagOrOperatorRE.MatchString(spec.Value) {
			return "", nil, usageErr(fmt.Errorf("bibliography tag %q contains the search operator ' || '; the Web API cannot match it literally", spec.Value))
		}
		tag := zoteroLiteralTagQuery(spec.Value)
		return "/items", map[string]string{"tag": tag}, nil
	case "query":
		return "/items", map[string]string{"q": spec.Value}, nil
	default:
		return "", nil, usageErr(fmt.Errorf("unsupported bibliography scope %q; use library, collection:KEY, tag:NAME, item:KEY, or query:TEXT", spec.Type))
	}
}

func decodeBibliographySelection(data json.RawMessage) (bibliographySelection, error) {
	rows, err := decodeListPage[map[string]any](data, "bibliography scope")
	if err != nil {
		return bibliographySelection{}, err
	}
	selection := bibliographySelection{
		Keys:      make([]string, 0, len(rows)),
		CiteKeys:  make(map[string]string, len(rows)),
		ItemTypes: make(map[string]string, len(rows)),
	}
	for _, row := range rows {
		key := strings.TrimSpace(jsonStringFieldFromMap(row, "key"))
		if key == "" {
			return bibliographySelection{}, apiErr(errors.New("bibliography scope returned an item without a key"))
		}
		selection.Keys = append(selection.Keys, key)
		selection.CiteKeys[key] = resolveCiteKey(
			jsonStringFieldFromMap(row, "citationKey"),
			jsonStringFieldFromMap(row, "extra"),
		)
		selection.ItemTypes[key] = strings.TrimSpace(jsonStringFieldFromMap(row, "itemType"))
	}
	return selection, nil
}

// citeableBibliographyKeys drops the notes, attachments and annotations,
// which no bibliography format renders as an entry.
func citeableBibliographyKeys(selection bibliographySelection) []string {
	keys := make([]string, 0, len(selection.Keys))
	for _, key := range selection.Keys {
		if bibliographyItemTypeIsCiteable(selection.ItemTypes[key]) {
			keys = append(keys, key)
		}
	}
	return keys
}

func checkBibliographyCiteKeys(keys []string, citeKeys map[string]string) error {
	missing := make([]string, 0)
	duplicateSet := make(map[string]bool)
	owners := make(map[string]string, len(keys))
	for _, key := range keys {
		citeKey := strings.TrimSpace(citeKeys[key])
		if citeKey == "" {
			missing = append(missing, key)
			continue
		}
		if first, exists := owners[citeKey]; exists && first != key {
			duplicateSet[citeKey] = true
		} else {
			owners[citeKey] = key
		}
	}
	duplicates := make([]string, 0, len(duplicateSet))
	for citeKey := range duplicateSet {
		duplicates = append(duplicates, citeKey)
	}
	sort.Strings(missing)
	sort.Strings(duplicates)
	if len(missing) > 0 || len(duplicates) > 0 {
		return &bibliographyCiteKeyError{Missing: missing, Duplicates: duplicates}
	}
	return nil
}

func bibliographyItemTypeIsCiteable(itemType string) bool {
	switch itemType {
	case "attachment", "note", "annotation":
		return false
	default:
		return true
	}
}

func fetchBibliographySelection(c *bibliographyReader, keys []string) (bibliographySelection, error) {
	selection := bibliographySelection{
		Keys:      keys,
		CiteKeys:  make(map[string]string, len(keys)),
		ItemTypes: make(map[string]string, len(keys)),
	}
	seen := make(map[string]bool, len(keys))
	for start := 0; start < len(keys); start += bibliographyChunkSize {
		end := start + bibliographyChunkSize
		if end > len(keys) {
			end = len(keys)
		}
		params := map[string]string{
			"format":  "json",
			"itemKey": strings.Join(keys[start:end], ","),
			"limit":   strconv.Itoa(end - start),
		}
		data, _, err := c.read("/items", params, 0)
		if err != nil {
			return bibliographySelection{}, err
		}
		page, err := decodeBibliographySelection(data)
		if err != nil {
			return bibliographySelection{}, err
		}
		for _, key := range page.Keys {
			seen[key] = true
			selection.CiteKeys[key] = page.CiteKeys[key]
			selection.ItemTypes[key] = page.ItemTypes[key]
		}
	}
	for _, key := range keys {
		if !seen[key] {
			return bibliographySelection{}, fmt.Errorf("nothing rendered: the Zotero Web API omitted scoped item %q; check that it exists, is not in the trash, and is synced to zotero.org", key)
		}
	}
	return selection, nil
}

func renderedBibliography(c *bibliographyReader, keys []string, format, style string, citeKeys map[string]string, manuscriptOrder bool) (json.RawMessage, error) {
	if format == "csljson" {
		merged := make([]json.RawMessage, 0, len(keys))
		for start := 0; start < len(keys); start += bibliographyChunkSize {
			end := start + bibliographyChunkSize
			if end > len(keys) {
				end = len(keys)
			}
			params := map[string]string{
				"format":  format,
				"itemKey": strings.Join(keys[start:end], ","),
				"limit":   strconv.Itoa(end - start),
			}
			data, err := c.render("/items", params, end-start)
			if err != nil {
				return nil, err
			}
			page, err := rewriteCSLJSONCiteKeys(data, citeKeys, keys[start:end])
			if err != nil {
				return nil, err
			}
			merged = append(merged, page...)
		}
		data, err := json.Marshal(merged)
		if err != nil {
			return nil, fmt.Errorf("marshaling merged CSL-JSON: %w", err)
		}
		return data, nil
	}

	var out bytes.Buffer
	bibTeX := format == "bibtex" || format == "biblatex"
	emitted := make(map[string]bool)
	for start := 0; start < len(keys); start += bibliographyChunkSize {
		end := start + bibliographyChunkSize
		if end > len(keys) {
			end = len(keys)
		}
		params := map[string]string{
			"format":  format,
			"itemKey": strings.Join(keys[start:end], ","),
		}
		if format == "bib" {
			if strings.TrimSpace(style) != "" {
				params["style"] = strings.TrimSpace(style)
			}
		} else {
			params["limit"] = strconv.Itoa(end - start)
		}
		if manuscriptOrder && format != "bib" {
			// JSON export fields retain item identities even when Zotero sorts
			// the response by dateModified rather than the requested key list.
			params["format"] = "json"
			params["include"] = format
		}
		data, err := c.render("/items", params, end-start)
		if err != nil {
			return nil, err
		}
		if manuscriptOrder && format != "bib" {
			exports, err := decodeBibliographyExports(data, format, keys[start:end])
			if err != nil {
				return nil, err
			}
			for _, key := range keys[start:end] {
				text := exports[key]
				if bibTeX {
					// The manuscript cites this key, so another item must not
					// have taken it.
					renamed := deduplicateBibTeXCitationKeys(text, emitted)
					if cited := "{" + citeKeys[key] + ","; citeKeys[key] != "" && strings.Contains(text, cited) && !strings.Contains(renamed, cited) {
						return nil, fmt.Errorf("nothing written: another cited item exports the citation key %q of item %s; give those items distinct citation keys in Zotero", citeKeys[key], key)
					}
					text = renamed
				}
				if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
					out.WriteByte('\n')
				}
				out.WriteString(text)
			}
			continue
		}
		if bibTeX {
			// Zotero makes generated keys unique only within one request.
			data = json.RawMessage(deduplicateBibTeXCitationKeys(string(data), emitted))
		}
		out.Write(data)
		if end < len(keys) && len(data) > 0 && data[len(data)-1] != '\n' {
			out.WriteByte('\n')
		}
	}
	return out.Bytes(), nil
}

// renderBibliographyFeed renders a selection too large for one itemKey batch
// with a single request over its scope listing, or refuses.
func renderBibliographyFeed(c *bibliographyReader, feed *bibliographyFeed, entries int, style string) (json.RawMessage, error) {
	if feed == nil || entries > bibliographyBibLimit {
		return nil, usageErr(fmt.Errorf("cannot render %d entries as one sorted bibliography: the Zotero Web API takes %d item keys per request, and %d items only for a library, collection, tag or query scope; narrow the selection, or export it with --format csljson and render it with Pandoc (pandoc --citeproc --bibliography FILE), which has no entry limit; bibtex, biblatex and ris have none either", entries, bibliographyChunkSize, bibliographyBibLimit))
	}
	params := cloneStringMap(feed.params)
	params["format"] = "bib"
	// format=bib renders a note or an attachment as an entry of its own, and
	// counts it against the limit.
	params["itemType"] = "-attachment || note || annotation"
	if style = strings.TrimSpace(style); style != "" {
		params["style"] = style
	}
	return c.render(feed.path, params, entries)
}

func decodeBibliographyExports(data json.RawMessage, format string, keys []string) (map[string]string, error) {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decoding %s export records: %w", format, err)
	}
	requested := make(map[string]bool, len(keys))
	for _, key := range keys {
		requested[key] = true
	}
	byKey := make(map[string]string, len(entries))
	for _, entry := range entries {
		var key, text string
		if err := json.Unmarshal(entry["key"], &key); err != nil {
			return nil, fmt.Errorf("decoding %s export item key: %w", format, err)
		}
		if !requested[key] {
			return nil, fmt.Errorf("%s export returned unexpected item %q", format, key)
		}
		if _, duplicate := byKey[key]; duplicate {
			return nil, fmt.Errorf("%s export returned item %q more than once", format, key)
		}
		if err := json.Unmarshal(entry[format], &text); err != nil {
			return nil, fmt.Errorf("decoding %s export for item %q: %w", format, key, err)
		}
		if strings.TrimSpace(text) == "" {
			return nil, apiErr(fmt.Errorf("empty %s export for item %q", format, key))
		}
		byKey[key] = text
	}
	for _, key := range keys {
		_, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("%s export omitted scoped item %q", format, key)
		}
	}
	return byKey, nil
}

func rewriteCSLJSONCiteKeys(data json.RawMessage, citeKeys map[string]string, scopedKeys []string) ([]json.RawMessage, error) {
	var entries []map[string]any
	trimmed := bytes.TrimSpace(data)
	switch {
	case len(trimmed) > 0 && trimmed[0] == '[':
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("decoding CSL-JSON export array: %w", err)
		}
	case len(trimmed) > 0 && trimmed[0] == '{':
		var wrapped map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &wrapped); err != nil {
			return nil, fmt.Errorf("decoding CSL-JSON export object: %w", err)
		}
		if rawItems, ok := wrapped["items"]; ok {
			if err := json.Unmarshal(rawItems, &entries); err != nil {
				return nil, fmt.Errorf("decoding CSL-JSON export items: %w", err)
			}
		} else {
			var entry map[string]any
			if err := json.Unmarshal(trimmed, &entry); err != nil {
				return nil, fmt.Errorf("decoding CSL-JSON export entry: %w", err)
			}
			entries = []map[string]any{entry}
		}
	default:
		return nil, fmt.Errorf("decoding CSL-JSON export: expected an object or array")
	}

	requested := make(map[string]bool, len(scopedKeys))
	for _, key := range scopedKeys {
		requested[key] = true
	}
	byKey := make(map[string]json.RawMessage, len(entries))
	for _, entry := range entries {
		rawID, ok := entry["id"].(string)
		if !ok || strings.TrimSpace(rawID) == "" {
			fields := make([]string, 0, len(entry))
			for field := range entry {
				fields = append(fields, field)
			}
			sort.Strings(fields)
			return nil, fmt.Errorf("CSL-JSON entry has no Zotero item-key id; fields: %s", strings.Join(fields, ", "))
		}

		itemKey := rawID
		if !requested[itemKey] {
			// Zotero's CSL translator prefixes the item key with the numeric
			// library ID (for example, 12345/ABCD1234).
			if slash := strings.LastIndexByte(rawID, '/'); slash >= 0 {
				itemKey = rawID[slash+1:]
			}
		}
		if !requested[itemKey] {
			return nil, fmt.Errorf("CSL-JSON entry id %q does not match this export chunk", rawID)
		}
		citeKey := strings.TrimSpace(citeKeys[itemKey])
		if citeKey == "" {
			return nil, fmt.Errorf("CSL-JSON entry id %q has no scoped citation key", rawID)
		}
		if _, duplicate := byKey[itemKey]; duplicate {
			return nil, fmt.Errorf("CSL-JSON export returned item %q more than once", itemKey)
		}
		entry["id"] = citeKey
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, fmt.Errorf("encoding CSL-JSON entry %q: %w", rawID, err)
		}
		byKey[itemKey] = raw
	}

	out := make([]json.RawMessage, 0, len(scopedKeys))
	for _, key := range scopedKeys {
		raw, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("CSL-JSON export omitted scoped item %q", key)
		}
		out = append(out, raw)
	}
	return out, nil
}
