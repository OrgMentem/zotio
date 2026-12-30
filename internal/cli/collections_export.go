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
				if err := demoLiveRefusal("a " + format + " export"); err != nil {
					return err
				}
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
	var response *client.APIError
	if errors.As(err, &response) {
		return classifyAPIError(err, flags)
	}
	return err
}

// runMirrorCollectionExport emits the structured item JSON of a collection
// subtree through resolveRead, so --data-source, provenance, and the auto
// fallback to the mirror match every other list read.
func runMirrorCollectionExport(cmd *cobra.Command, flags *rootFlags, collKey, output string, flat bool, pageSize int) error {
	reader := &dataSourceItemReader{}
	if flags.dataSource != "local" {
		c, err := flags.newClient()
		if err != nil {
			return err
		}
		reader.c = c
	}
	ctx, readFlags, err := verifyCollectionExists(cmd.Context(), reader.c, flags, collKey)
	if err != nil {
		return err
	}
	reader.flags = readFlags
	items := make([]json.RawMessage, 0)
	if err := writeCollectionExport(cmd, flags, exportFormatJSON, output, func(w io.Writer) error {
		items = items[:0]
		if err := newCollectionWalk(ctx, reader, flat, pageSize).collectItems(collKey, &items); err != nil {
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
		return printRunReport(cmd.OutOrStdout(), result, flags, !flags.dryRun)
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

// collectionExportClient reads item and subcollection listings. The headers
// bound each listing and detect changes during the walk. A mirror page has none.
type collectionExportClient interface {
	GetWithResponseHeadersContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error)
}

// dataSourceItemReader routes enumeration reads through resolveRead, so the
// export honors --data-source local|live|auto with the same policy,
// provenance, and auto fallback as every other list read. The first read picks
// the source for the whole export: live and mirror offsets do not address the
// same rows.
type dataSourceItemReader struct {
	c     *client.Client
	flags *rootFlags
	prov  DataProvenance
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
		return nil, nil, classifyAPIError(err, &flags)
	}
	// A keyed read can cache the collection without ever syncing its
	// children. Never publish a subtree from that cache or a partial sync.
	if prov.Source == "local" && (prov.SyncedAt == nil || prov.unfinishedPass != "") {
		return nil, nil, snapshotNeedsSync(resource)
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

// collectionWalk follows one collection subtree for an export or delete preview.
type collectionWalk struct {
	ctx      context.Context
	c        collectionExportClient
	flat     bool
	pageSize int
	visited  map[string]bool
	// seenItems holds the keys already exported: an item filed in several
	// collections of the subtree is still one record.
	seenItems map[string]bool
	// pin holds the library version across the subtree and the Total-Results of
	// the collection being walked.
	pin           exportCheckpoint
	versionPinned bool
	childVersion  string
}

func newCollectionWalk(ctx context.Context, c collectionExportClient, flat bool, pageSize int) *collectionWalk {
	return &collectionWalk{ctx: ctx, c: c, flat: flat, pageSize: exportPageSize(pageSize), visited: make(map[string]bool), seenItems: make(map[string]bool)}
}

// readPage reads one page of a listing and refuses it when the library
// changed since the walk started. totals pins the listing's Total-Results.
func (w *collectionWalk) readPage(path string, start int, params map[string]string, totals *exportCheckpoint) (json.RawMessage, error) {
	data, headers, err := w.c.GetWithResponseHeadersContext(w.ctx, path, params)
	if err != nil {
		return nil, err
	}
	// Text formats may already be on stdout, so the refusal claims nothing
	// about what was written.
	const remedy = "rerun the export"
	if err := pinExportVersion(&w.pin, &w.versionPinned, path, start, headers, remedy); err != nil {
		return nil, err
	}
	if err := pinExportTotal(totals, path, start, headers, remedy); err != nil {
		return nil, err
	}
	return data, nil
}

func exportCollection(ctx context.Context, c collectionExportClient, out io.Writer, collKey, format string, flat bool, pageSize int) error {
	w := newCollectionWalk(ctx, c, flat, pageSize)
	if format == "csljson" {
		items := make([]json.RawMessage, 0)
		if err := w.walk(collKey, format, func(page []json.RawMessage) error {
			data, _, _, err := snapshotPageBytes(page, format, nil)
			if err != nil || len(data) == 0 {
				return err
			}
			var records []json.RawMessage
			if err := json.Unmarshal([]byte("["+string(data)+"]"), &records); err != nil {
				return apiErr(fmt.Errorf("decoding CSL-JSON of collection %s: %w", collKey, err))
			}
			items = append(items, records...)
			return nil
		}); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(items)
	}
	citationKeys := make(map[string]bool)
	return w.walk(collKey, format, func(page []json.RawMessage) error {
		var text bytes.Buffer
		for _, item := range page {
			data, entries, _, err := snapshotPageBytes([]json.RawMessage{item}, format, citationKeys)
			if err != nil {
				return err
			}
			text.Write(data)
			// Each item is rendered alone, so its record must end its line.
			if entries > 0 && !bytes.HasSuffix(data, []byte("\n")) {
				text.WriteByte('\n')
			}
		}
		if text.Len() == 0 {
			return nil
		}
		_, err := fmt.Fprintln(out, strings.TrimSpace(text.String()))
		return err
	})
}

// walk hands visit the items of the subtree not exported yet, one listing page
// at a time. A non-empty format asks each item to carry that translator
// rendering.
func (w *collectionWalk) walk(collKey, format string, visit func([]json.RawMessage) error) error {
	if w.visited[collKey] {
		return nil
	}
	w.visited[collKey] = true

	if err := w.forEachItemPage(collKey, format, visit); err != nil {
		return err
	}

	if w.flat {
		return nil
	}

	subcols, _, err := w.subcollections(collKey)
	if err != nil {
		return err
	}
	for _, sub := range subcols {
		fields, _ := sub["data"].(map[string]any)
		if trashed, _ := trashFlagState(fields["deleted"]); trashed {
			continue
		}
		key := subcollectionKey(sub)
		if err := w.walk(key, format, visit); err != nil {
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

// forEachItemPage walks every page of a collection's item listing. One JSON
// page carries the keys, the items and, for a translator format, each item's
// rendering, so nothing is read twice or selected by key from the server: the
// desktop API answers an itemKey query with the items' children too.
//
// An empty format sends no format parameter, which lets the walk run through
// resolveRead: its local item planner refuses a format it cannot render (see
// resolveLocalItemList).
func (w *collectionWalk) forEachItemPage(collKey, format string, visit func([]json.RawMessage) error) error {
	// url-encode path param to prevent segment injection.
	path := "/collections/" + url.PathEscape(collKey) + "/items"
	w.pin.TotalResults = nil
	listed := make(map[string]bool)
	for start := 0; ; start += w.pageSize {
		params := map[string]string{
			"limit": strconv.Itoa(w.pageSize),
			"start": strconv.Itoa(start),
		}
		if format != "" {
			params["format"] = "json"
			params["include"] = "data," + format
		}
		data, err := w.readPage(path, start, params, &w.pin)
		if err != nil {
			return fmt.Errorf("fetching items for collection %s: %w", collKey, err)
		}
		page, err := decodeListPage[json.RawMessage](data, fmt.Sprintf("items for collection %s at start %d", collKey, start))
		if err != nil {
			return err
		}
		// Without Total-Results a short page is the last one.
		done := len(page) < w.pageSize
		if total := w.pin.TotalResults; total != nil {
			next := start + len(page)
			if next > *total || (done && next < *total) {
				return apiErr(fmt.Errorf("items for collection %s at start %d disagree with Total-Results %d", collKey, start, *total))
			}
			done = next >= *total
		}
		fresh := make([]json.RawMessage, 0, len(page))
		for _, item := range page {
			key := exportItemKey(item)
			if key == "" {
				return apiErr(fmt.Errorf("an item of collection %s has no key", collKey))
			}
			// A repeat inside one listing means the offsets moved, so another
			// item was skipped. A repeat from another collection is one item
			// filed twice.
			if listed[key] {
				return preconditionErr(fmt.Errorf("pagination for collection %s repeated item %s at start %d: the library changed during the export, or the server ignored start; rerun the export", collKey, key, start))
			}
			listed[key] = true
			if !w.seenItems[key] {
				w.seenItems[key] = true
				fresh = append(fresh, item)
			}
		}
		if err := visit(fresh); err != nil {
			return fmt.Errorf("exporting items of collection %s: %w", collKey, err)
		}
		if done {
			return nil
		}
	}
}

// collectItems walks a collection subtree's structured item JSON, which both
// the live API and the synced mirror serve.
func (w *collectionWalk) collectItems(collKey string, items *[]json.RawMessage) error {
	return w.walk(collKey, "", func(page []json.RawMessage) error {
		*items = append(*items, page...)
		return nil
	})
}

// subcollections returns the direct children that the plane lists. Each has a
// key; those in the trash carry data.deleted. verified reports whether
// Total-Results confirmed that the listing is whole.
func (w *collectionWalk) subcollections(collKey string) (rows []map[string]any, verified bool, err error) {
	path := "/collections/" + url.PathEscape(collKey) + "/collections"
	listed := make(map[string]bool)
	var totals pageTotals
	for start := 0; ; start += zoteroPageMax {
		data, headers, err := w.c.GetWithResponseHeadersContext(w.ctx, path, map[string]string{
			"limit": strconv.Itoa(zoteroPageMax),
			"start": strconv.Itoa(start),
		})
		if err != nil {
			return nil, false, fmt.Errorf("fetching subcollections for %s: %w", collKey, err)
		}
		// Not every endpoint supplies a version. Compare those that do
		// across all parents, including the item listing during an export.
		if version := strings.TrimSpace(headers.Get("Last-Modified-Version")); version != "" {
			if w.childVersion == "" {
				w.childVersion = w.pin.LibraryVersion
			}
			if w.childVersion != "" && w.childVersion != version {
				return nil, false, preconditionErr(fmt.Errorf("the library changed while listing subcollections of %s (version %s, then %s); rerun the command", collKey, w.childVersion, version))
			}
			w.childVersion = version
		}
		page, err := decodeListPage[map[string]any](data, fmt.Sprintf("subcollections for %s at start %d", collKey, start))
		if err != nil {
			return nil, false, err
		}
		for _, sub := range page {
			key := subcollectionKey(sub)
			if key == "" {
				return nil, false, apiErr(fmt.Errorf("a subcollection of %s has no key", collKey))
			}
			if listed[key] {
				return nil, false, preconditionErr(fmt.Errorf("pagination for subcollections of %s repeated %s: the library changed or the server ignored start %d", collKey, key, start))
			}
			listed[key] = true
		}
		rows = append(rows, page...)
		if err := totals.observe(headers.Get("Total-Results"), start, len(page)); err != nil {
			return nil, false, apiErr(fmt.Errorf("subcollections of %s: %w", collKey, err))
		}
		if len(page) < zoteroPageMax || (totals.known && start+len(page) == totals.total) {
			if err := totals.finish(start + len(page)); err != nil {
				return nil, false, apiErr(fmt.Errorf("subcollections of %s: %w", collKey, err))
			}
			return rows, totals.verified(), nil
		}
	}
}
