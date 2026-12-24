// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

// exportFormatJSON is the only export format the local mirror can serve: it is
// the structured Zotero item JSON the store already holds. bibtex, ris, and
// csljson are produced by Zotero's export translators, which run inside the
// desktop app and are therefore live-only.
const exportFormatJSON = "json"

func newCollectionsExportCmd(flags *rootFlags) *cobra.Command {
	var flagFormat string
	var flagOutput string
	var flagFlat bool
	var flagPageSize int

	cmd := &cobra.Command{
		Use:   "export <collectionKey>",
		Short: "Export a collection (and subcollections) as BibTeX, RIS, CSL-JSON, or item JSON",
		Long: `Recursively walks a collection and all its subcollections, then emits a
single combined export in the requested format. Use --flat to export only
the top-level collection without recursing into subcollections.

bibtex, ris, and csljson are rendered by Zotero's export translators, so they
need Zotero desktop running. --format json emits the structured item JSON the
synced mirror already holds, so it also works with Zotero closed
(--data-source local, or auto once the local API stops answering).

The collection must exist: an unknown key exits 3 before anything is written.
Under --json or --agent, bibtex and ris output is wrapped as
{"format": ..., "content": ...}. With --output the file is replaced atomically
and the result reports whether it replaced an existing file; with --dry-run
nothing is written, not even a lock file, and the result reports what would be.`,
		Example: `  # Export collection as BibTeX (default)
  zotio collections export ABCD2345

  # Export as RIS to a file
  zotio collections export ABCD2345 --format ris -o refs.ris

  # Preview the file write without creating it
  zotio collections export ABCD2345 -o refs.bib --dry-run

  # Export the whole subtree's item JSON from the synced mirror, Zotero closed
  zotio collections export ABCD2345 --format json --data-source local

  # Export without descending into subcollections
  zotio collections export ABCD2345 --flat`,
		// The capability registry declares live_local_api for the default
		// (translator-rendered) route, but central preflight cannot read
		// --format, so it would refuse the offline `--format json` route too.
		// Enforcement therefore happens in refuseTranslatorExport, which emits
		// the same precondition_unmet envelope and exit code, only for the
		// formats that actually need Zotero.
		Annotations: map[string]string{"mcp:read-only": "true", "mcp:writes-files": "true", preflightAnnotationKey: preflightAnnotationSkip},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			collKey := args[0]

			format := flagFormat
			if format == "" {
				format = "bibtex"
			}
			switch format {
			case "bibtex", "ris", "csljson", exportFormatJSON:
			default:
				return usageErr(fmt.Errorf("unknown format %q: use bibtex, ris, csljson, or json", format))
			}
			if flagPageSize < 0 {
				return usageErr(fmt.Errorf("invalid --page-size %d: must be 0 (default) or greater", flagPageSize))
			}

			if format == exportFormatJSON {
				return runMirrorCollectionExport(cmd, flags, collKey, flagOutput, flagFlat, flagPageSize)
			}
			if flags.dataSource == "local" {
				return refuseTranslatorExport(cmd, flags, format, "--data-source local cannot reach Zotero's export translators")
			}
			return runTranslatorCollectionExport(cmd, flags, collKey, format, flagOutput, flagFlat, flagPageSize)
		},
	}
	cmd.Flags().StringVar(&flagFormat, "format", "bibtex", "Export format: bibtex, ris, csljson, json (json is the offline-capable format)")
	cmd.Flags().StringVarP(&flagOutput, "output", "o", "", "Write output to this file instead of stdout (replaced atomically)")
	cmd.Flags().BoolVar(&flagFlat, "flat", false, "Export only the top-level collection, skip subcollections")
	cmd.Flags().IntVar(&flagPageSize, "page-size", zoteroPageMax, "Items fetched per API request (max 100); the export always walks every page")

	return cmd
}

// runTranslatorCollectionExport renders bibtex/ris/csljson through Zotero's
// export translators. The read has exactly one plane, so it uses the client
// directly instead of resolveRead: an unreachable desktop becomes the same
// precondition refusal rather than a mirror dump that could not carry the
// rendering anyway.
func runTranslatorCollectionExport(cmd *cobra.Command, flags *rootFlags, collKey, format, output string, flat bool, pageSize int) error {
	c, err := flags.newClient()
	if err != nil {
		return err
	}
	// Zotero's local API answers /collections/<unknown>/items with the whole
	// library, so the collection is proven to exist before anything is read
	// for the export or written.
	if _, err := c.Get(replacePathParam("/collections/{collectionKey}", "collectionKey", collKey), nil); err != nil {
		if isNetworkError(err) {
			return refuseTranslatorExport(cmd, flags, format, "Zotero desktop's local API is unreachable")
		}
		return classifyAPIError(err, flags)
	}
	err = writeCollectionExport(cmd, flags, format, output, func(w io.Writer) error {
		return exportCollection(cmd.Context(), c, w, collKey, format, flat, pageSize)
	})
	if isNetworkError(err) {
		return refuseTranslatorExport(cmd, flags, format, "Zotero desktop's local API is unreachable")
	}
	return err
}

// runMirrorCollectionExport emits the structured item JSON of a collection
// subtree through resolveRead, so --data-source, provenance, and the auto
// fallback to the mirror match every other list read.
func runMirrorCollectionExport(cmd *cobra.Command, flags *rootFlags, collKey, output string, flat bool, pageSize int) error {
	reader := &dataSourceItemReader{ctx: cmd.Context(), flags: flags}
	if flags.dataSource != "local" {
		c, err := flags.newClient()
		if err != nil {
			return err
		}
		reader.c = c
	}
	if err := verifyCollectionExists(cmd.Context(), reader.c, flags, collKey); err != nil {
		return err
	}
	items := make([]json.RawMessage, 0)
	if err := writeCollectionExport(cmd, flags, exportFormatJSON, output, func(w io.Writer) error {
		items = items[:0]
		if err := newCollectionWalk(cmd.Context(), reader, flat, pageSize).collectItems(collKey, "", &items); err != nil {
			return err
		}
		return json.NewEncoder(w).Encode(items)
	}); err != nil {
		return err
	}
	printProvenance(cmd, len(items), reader.prov)
	return nil
}

// collectionExportResult reports a collections export that targeted a file.
// Replaced says whether a file already at Output was replaced; under --dry-run
// it says whether one would be, and Bytes is what would be written.
type collectionExportResult struct {
	Output   string `json:"output"`
	Format   string `json:"format"`
	Bytes    int64  `json:"bytes"`
	Replaced bool   `json:"replaced"`
	DryRun   bool   `json:"dry_run,omitempty"`
}

func (r collectionExportResult) message() string {
	switch {
	case r.DryRun && r.Replaced:
		return fmt.Sprintf("Dry run: would write %d bytes of %s to %s, replacing the existing file; nothing was written", r.Bytes, r.Format, r.Output)
	case r.DryRun:
		return fmt.Sprintf("Dry run: would write %d bytes of %s to new file %s; nothing was written", r.Bytes, r.Format, r.Output)
	case r.Replaced:
		return fmt.Sprintf("Exported %d bytes of %s to %s (replaced the existing file)", r.Bytes, r.Format, r.Output)
	default:
		return fmt.Sprintf("Exported %d bytes of %s to %s", r.Bytes, r.Format, r.Output)
	}
}

// exportByteCounter counts the bytes written through it; a nil w discards them.
type exportByteCounter struct {
	w io.Writer
	n int64
}

func (c *exportByteCounter) Write(p []byte) (int, error) {
	if c.w == nil {
		c.n += int64(len(p))
		return len(p), nil
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeCollectionExport publishes an export to stdout or, under --output, to a
// file under a writer lock. Under --dry-run it runs the export against a
// discarding writer, so the reads happen and the result reports the size, but
// no file, temporary file, or lock sibling is created.
func writeCollectionExport(cmd *cobra.Command, flags *rootFlags, format, output string, emit func(io.Writer) error) error {
	if output == "" {
		if flags.asJSON && (format == "bibtex" || format == "ris") {
			// A text payload is wrapped so --json/--agent always yields one
			// JSON document. Nothing is printed unless the whole walk succeeds.
			var buf bytes.Buffer
			if err := emit(&buf); err != nil {
				return err
			}
			return printJSONFiltered(cmd.OutOrStdout(), map[string]any{"format": format, "content": buf.String()}, flags)
		}
		// Stdout stays unbuffered: wrapping it would delay broken-pipe
		// detection and keep fetching pages after the consumer exited.
		return emit(cmd.OutOrStdout())
	}

	result := collectionExportResult{Output: output, Format: format, DryRun: flags.dryRun}
	if flags.dryRun {
		replaced, err := checkAtomicOutputTarget(output)
		if err != nil {
			return err
		}
		counter := &exportByteCounter{}
		if err := emit(counter); err != nil {
			return err
		}
		result.Replaced, result.Bytes = replaced, counter.n
	} else {
		lockPath, canonicalTarget, err := outputWriterLockPath(output)
		if err != nil {
			return fmt.Errorf("resolving output path: %w", err)
		}
		// The lock precedes the first item read, and covers the atomic
		// publication that keeps a mid-walk failure from replacing the
		// previous artifact with a valid-looking partial bibliography. The
		// callers' collection-existence check runs before this lock (see
		// ADR-0005, Amendments), so an unknown collection or an unreachable
		// desktop wins over a busy target.
		if err := withPathWriterLock(cmd, lockPath, fmt.Sprintf("collections export to %q", canonicalTarget), func() error {
			replaced, err := checkAtomicOutputTarget(output)
			if err != nil {
				return err
			}
			result.Replaced = replaced
			return withAtomicOutputFile(output, exportOutputFileMode, func(w io.Writer) error {
				counter := &exportByteCounter{w: w}
				err := emit(counter)
				result.Bytes = counter.n
				return err
			})
		}); err != nil {
			return err
		}
	}
	if flags.asJSON {
		return printJSONFiltered(cmd.OutOrStdout(), result, flags)
	}
	if !flags.quiet {
		fmt.Fprintln(cmd.ErrOrStderr(), result.message())
	}
	return nil
}

// refuseTranslatorExport refuses a rendered export that cannot reach Zotero,
// and names the offline route.
//
// The mirror stores Zotero's item JSON, never translator output, and the gap is
// not cosmetic: Better BibTeX citation keys live in Zotero, so a locally
// invented .bib key would compile into a manuscript and break the citation
// resolution far away from this command, without ever failing here. Refusing
// loudly (exit 9) is the honest answer.
func refuseTranslatorExport(cmd *cobra.Command, flags *rootFlags, format, detail string) error {
	remediation := append([]string{
		"Export the structured item JSON the mirror can serve: 'zotio collections export <key> --format json --data-source local'.",
	}, remediationFor(cmd.Context(), flags, preconditionLiveLocalAPI)...)
	return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "collections export", preconditionLiveLocalAPI,
		fmt.Sprintf("--format %s is rendered by Zotero's export translators, which the synced mirror cannot produce: %s", format, detail),
		remediation)
}

// zoteroPageMax is the API's hard ceiling on `limit` for a multi-object read.
// The server silently clamps anything larger, which is exactly how a
// single-shot export truncated a large collection without reporting it.
const zoteroPageMax = 100

// collectionItemReader is the read surface the subcollection walk needs.
type collectionItemReader interface {
	Get(path string, params map[string]string) (json.RawMessage, error)
}

// collectionExportClient is the read surface of an item walk. The response
// headers bound the walk (BibTeX and RIS come back as one opaque document) and
// show a library that changes under it. A mirror-served page has none.
type collectionExportClient interface {
	collectionItemReader
	GetWithResponseHeadersContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error)
}

// dataSourceItemReader routes enumeration reads through resolveRead, so the
// export honors --data-source local|live|auto with the same policy,
// provenance, and auto fallback as every other list read. The first read picks
// the source for the whole export: live and mirror offsets do not address the
// same rows.
type dataSourceItemReader struct {
	ctx   context.Context
	c     *client.Client
	flags *rootFlags
	prov  DataProvenance
}

func (r *dataSourceItemReader) Get(path string, params map[string]string) (json.RawMessage, error) {
	data, _, err := r.GetWithResponseHeadersContext(r.ctx, path, params)
	return data, err
}

func (r *dataSourceItemReader) GetWithResponseHeadersContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error) {
	resource := "collections"
	if _, _, _, itemList := parseItemListPath(path); itemList {
		resource = "items"
	}
	flags := *r.flags
	switch r.prov.Source {
	case "local":
		flags.dataSource = "local"
	case "live":
		// A later fallback is refused below, so its note would mislead.
		flags.quiet = true
	}
	var headers http.Header
	data, prov, err := resolveReadViaClient(ctx, r.c, &flags, resource, true, path, params, func() (json.RawMessage, error) {
		body, live, err := r.c.GetWithResponseHeadersContext(ctx, path, params)
		headers = live
		return body, err
	})
	if err != nil {
		return nil, nil, err
	}
	if r.prov.Source == "" {
		r.prov = prov
	} else if prov.Source != r.prov.Source {
		return nil, nil, preconditionErr(errors.New("Zotero's API became unreachable during the export, and mirror pages do not continue live ones; rerun, or use --data-source local"))
	}
	return data, headers, nil
}

// exportPageSize clamps the requested page size to what the API will actually
// serve. --page-size is a per-request page size, not a cap on the export.
func exportPageSize(requested int) int {
	if requested <= 0 || requested > zoteroPageMax {
		return zoteroPageMax
	}
	return requested
}

// repeatedPage reports whether the API handed back the same bytes as the
// previous page, which means it ignored `start`. Without this check a paged
// export against such a server would stream page one forever.
func repeatedPage(prev, cur []byte) bool {
	return prev != nil && bytes.Equal(prev, cur)
}

func isBlankExportPage(data []byte) bool {
	content := strings.TrimSpace(string(data))
	return content == "" || content == "[]" || content == "null"
}

func subcollectionKey(sub map[string]any) string {
	if key, _ := sub["key"].(string); key != "" {
		return key
	}
	if data, ok := sub["data"].(map[string]any); ok {
		key, _ := data["key"].(string)
		return key
	}
	return ""
}

// collectionWalk is one export of a collection subtree.
type collectionWalk struct {
	ctx      context.Context
	c        collectionExportClient
	flat     bool
	pageSize int
	visited  map[string]bool
	// pin holds the library version across the subtree and the Total-Results of
	// the collection being walked.
	pin           exportCheckpoint
	versionPinned bool
}

func newCollectionWalk(ctx context.Context, c collectionExportClient, flat bool, pageSize int) *collectionWalk {
	return &collectionWalk{ctx: ctx, c: c, flat: flat, pageSize: exportPageSize(pageSize), visited: make(map[string]bool)}
}

// readPage reads one page of a collection's item listing and refuses it when
// the library changed since the walk started.
func (w *collectionWalk) readPage(path string, start int, params map[string]string) (json.RawMessage, error) {
	data, headers, err := w.c.GetWithResponseHeadersContext(w.ctx, path, params)
	if err != nil {
		return nil, err
	}
	const remedy = "nothing was exported; rerun the export"
	if err := pinExportVersion(&w.pin, &w.versionPinned, path, start, headers, remedy); err != nil {
		return nil, err
	}
	if err := pinExportTotal(&w.pin, path, start, headers, remedy); err != nil {
		return nil, err
	}
	return data, nil
}

func exportCollection(ctx context.Context, c collectionExportClient, out io.Writer, collKey, format string, flat bool, pageSize int) error {
	w := newCollectionWalk(ctx, c, flat, pageSize)
	if format == "csljson" {
		items := make([]json.RawMessage, 0)
		if err := w.collectItems(collKey, format, &items); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(items)
	}
	return w.exportText(out, collKey, format, make(map[string]bool))
}

func (w *collectionWalk) exportText(out io.Writer, collKey, format string, citationKeys map[string]bool) error {
	if w.visited[collKey] {
		return nil
	}
	w.visited[collKey] = true

	if err := w.forEachItemPage(collKey, format, func(data json.RawMessage) error {
		if format == "bibtex" {
			data = json.RawMessage(deduplicateBibTeXCitationKeys(string(data), citationKeys))
		}
		_, err := fmt.Fprintln(out, strings.TrimSpace(string(data)))
		return err
	}); err != nil {
		return err
	}

	if w.flat {
		return nil
	}

	subcols, err := fetchSubcollectionKeys(w.c, collKey)
	if err != nil {
		return err
	}
	for _, key := range subcols {
		if err := w.exportText(out, key, format, citationKeys); err != nil {
			return fmt.Errorf("exporting subcollection %s: %w", key, err)
		}
	}
	return nil
}

// deduplicateBibTeXCitationKeys keeps every citation key unique across a
// combined export. Zotero only coordinates keys within one translator call.
func deduplicateBibTeXCitationKeys(page string, emitted map[string]bool) string {
	var out strings.Builder
	copied, depth := 0, 0
	for i := 0; i < len(page); i++ {
		switch page[i] {
		case '\\':
			if i+1 < len(page) {
				i++
			}
		case '%':
			// Inside braces % is field content, such as an unescaped URL.
			for depth == 0 && i < len(page) && page[i] != '\n' {
				i++
			}
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case '@':
			if depth != 0 {
				continue
			}

			typeStart := i + 1
			typeEnd := typeStart
			for typeEnd < len(page) && isBibTeXEntryTypeByte(page[typeEnd]) {
				typeEnd++
			}
			if typeEnd == typeStart {
				continue
			}
			brace := typeEnd
			for brace < len(page) && isBibTeXWhitespace(page[brace]) {
				brace++
			}
			if brace == len(page) || page[brace] != '{' {
				continue
			}
			if typeName := page[typeStart:typeEnd]; strings.EqualFold(typeName, "comment") || strings.EqualFold(typeName, "preamble") || strings.EqualFold(typeName, "string") {
				continue
			}
			comma := bibTeXCitationKeyEnd(page, brace+1)
			if comma < 0 {
				continue
			}

			key := page[brace+1 : comma]
			if key == "" {
				continue
			}
			out.WriteString(page[copied : brace+1])
			if emitted[key] {
				for suffix := 1; ; suffix++ {
					candidate := fmt.Sprintf("%s-%d", key, suffix)
					if !emitted[candidate] {
						key = candidate
						break
					}
				}
			}
			emitted[key] = true
			out.WriteString(key)
			copied = comma
		}
	}
	out.WriteString(page[copied:])
	return out.String()
}

func isBibTeXEntryTypeByte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

func isBibTeXWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func bibTeXCitationKeyEnd(page string, start int) int {
	for i := start; i < len(page); i++ {
		switch page[i] {
		case '\\':
			if i+1 < len(page) {
				i++
			}
		case ',':
			return i
		case '{', '}', '\r', '\n', '%':
			return -1
		}
	}
	return -1
}

// forEachItemPage walks every page of a collection's items, handing
// each non-blank page to emit.
//
// An export format returns an opaque document rather than a countable array,
// so Total-Results bounds the walk when the API sends it. Without that header,
// keys at the next offset establish whether another page exists. Keys also
// verify that a server honored start, because opaque export bytes can repeat
// for distinct, unrenderable items.
func (w *collectionWalk) forEachItemPage(collKey, format string, emit func(json.RawMessage) error) error {
	pageSize := w.pageSize
	w.pin.TotalResults = nil
	// url-encode path param to prevent segment injection.
	path := "/collections/" + url.PathEscape(collKey) + "/items"
	seenPageKeys := make(map[string]bool)
	for start := 0; ; start += pageSize {
		data, err := w.readPage(path, start, map[string]string{
			"format": format,
			"limit":  strconv.Itoa(pageSize),
			"start":  strconv.Itoa(start),
		})
		if err != nil {
			return fmt.Errorf("fetching items for collection %s: %w", collKey, err)
		}

		next := start + pageSize
		if total := w.pin.TotalResults; total != nil {
			count := *total
			if count == 0 {
				return nil
			}
			if start >= count {
				return fmt.Errorf("pagination for collection %s exceeded Total-Results %d", collKey, count)
			}
			key, found, err := collectionKeyAt(w.c, collKey, start)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("pagination for collection %s ended before Total-Results %d", collKey, count)
			}
			if seenPageKeys[key] {
				return fmt.Errorf("pagination for collection %s ignored start %d", collKey, start)
			}
			seenPageKeys[key] = true
			if !isBlankExportPage(data) {
				if err := emit(data); err != nil {
					return err
				}
			}
			if next >= count {
				return nil
			}
			continue
		}

		if !isBlankExportPage(data) {
			if err := emit(data); err != nil {
				return err
			}
		}
		key, found, err := collectionKeyAt(w.c, collKey, next)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if start == 0 {
			firstKey, firstFound, err := collectionKeyAt(w.c, collKey, start)
			if err != nil {
				return err
			}
			if !firstFound {
				return fmt.Errorf("pagination for collection %s returned a key at %d but not %d", collKey, next, start)
			}
			seenPageKeys[firstKey] = true
		}
		if seenPageKeys[key] {
			return fmt.Errorf("pagination for collection %s ignored start %d", collKey, next)
		}
		seenPageKeys[key] = true
	}
}

// collectionKeyAt returns the first item key at offset start. Key responses
// remain countable even when an export translator omits an item entirely.
func collectionKeyAt(c collectionExportClient, collKey string, start int) (string, bool, error) {
	// url-encode path param to prevent segment injection.
	data, err := c.Get("/collections/"+url.PathEscape(collKey)+"/items", map[string]string{
		"format": "keys",
		"limit":  "1",
		"start":  strconv.Itoa(start),
	})
	if err != nil {
		return "", false, fmt.Errorf("checking for item key in collection %s: %w", collKey, err)
	}
	key := strings.TrimSpace(string(data))
	if key == "" || key == "[]" || key == "null" {
		return "", false, nil
	}
	if newline := strings.IndexByte(key, '\n'); newline >= 0 {
		key = strings.TrimSpace(key[:newline])
	}
	return key, key != "", nil
}

// collectItems walks a collection subtree's countable-array formats:
// csljson (a translator array) and, with an empty format, the structured item
// JSON both the live API and the synced mirror serve. An empty format is what
// lets this walk run through resolveRead — the local item planner deliberately
// refuses to serve a `format` it cannot render (see resolveLocalItemList).
func (w *collectionWalk) collectItems(collKey, format string, items *[]json.RawMessage) error {
	if w.visited[collKey] {
		return nil
	}
	w.visited[collKey] = true

	pageSize := w.pageSize
	w.pin.TotalResults = nil
	// url-encode path param to prevent segment injection.
	path := "/collections/" + url.PathEscape(collKey) + "/items"
	var prev []byte
	for start := 0; ; start += pageSize {
		params := map[string]string{
			"limit": strconv.Itoa(pageSize),
			"start": strconv.Itoa(start),
		}
		if format != "" {
			params["format"] = format
		}
		data, err := w.readPage(path, start, params)
		if err != nil {
			return fmt.Errorf("fetching items for collection %s: %w", collKey, err)
		}
		if repeatedPage(prev, data) {
			return fmt.Errorf("pagination for collection %s ignored start %d", collKey, start)
		}
		prev = data

		page, err := decodeListPage[json.RawMessage](data, fmt.Sprintf("items for collection %s at start %d", collKey, start))
		if err != nil {
			return err
		}
		*items = append(*items, page...)
		// These formats are countable arrays, so a short page is the last page
		// and no response header is needed to know it.
		if len(page) < pageSize {
			break
		}
	}

	if w.flat {
		return nil
	}
	subcols, err := fetchSubcollectionKeys(w.c, collKey)
	if err != nil {
		return err
	}
	for _, key := range subcols {
		if err := w.collectItems(key, format, items); err != nil {
			return fmt.Errorf("exporting subcollection %s: %w", key, err)
		}
	}
	return nil
}

// fetchSubcollectionKeys returns every child collection key. The subcollection
// read was previously unpaginated, so the API's default page size silently
// dropped whole subtrees from a broad collection's export.
func fetchSubcollectionKeys(c collectionItemReader, collKey string) ([]string, error) {
	// url-encode path param to prevent segment injection.
	path := "/collections/" + url.PathEscape(collKey) + "/collections"
	var keys []string
	var prev []byte
	for start := 0; ; start += zoteroPageMax {
		data, err := c.Get(path, map[string]string{
			"limit": strconv.Itoa(zoteroPageMax),
			"start": strconv.Itoa(start),
		})
		if err != nil {
			return nil, fmt.Errorf("fetching subcollections for %s: %w", collKey, err)
		}
		if repeatedPage(prev, data) {
			return nil, fmt.Errorf("pagination for subcollections of %s ignored start %d", collKey, start)
		}
		prev = data

		page, err := decodeListPage[map[string]any](data, fmt.Sprintf("subcollections for %s at start %d", collKey, start))
		if err != nil {
			return nil, err
		}
		for _, sub := range page {
			if key := subcollectionKey(sub); key != "" {
				keys = append(keys, key)
			}
		}
		if len(page) < zoteroPageMax {
			return keys, nil
		}
	}
}
