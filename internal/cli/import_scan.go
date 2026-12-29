// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `import scan` — a read-only, library-aware triage of a PDF
// folder. It deliberately does NOT re-implement Zotero's "Retrieve Metadata for
// PDF" (recognizer + file upload). Instead it answers the question the Zotero GUI
// cannot: which of these PDFs are duplicates of items I already have, which match
// an item that is missing its PDF, and which are genuinely new — so the user can
// decide what to import. DOI extraction is dependency-free (filename + the PDF's
// uncompressed embedded metadata); no PDF parser, no writes.

package cli

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// doiScanRE matches a DOI in a filename or raw PDF bytes; tighter than the URL
// variant so it stops at whitespace/binary rather than over-capturing.
// Wiley's old SICI form holds one "<…>" group.
var doiScanRE = regexp.MustCompile(`10\.\d{4,9}/(?:(?i:\(SICI\))[A-Za-z0-9._;()/:\-]+<[A-Za-z0-9.:\-]+>[A-Za-z0-9._;#\-]+|[A-Za-z0-9._;()/:\-]+)`)

// siciEndRE is the control segment that ends a complete SICI: ";2-2", ";2-#".
var siciEndRE = regexp.MustCompile(`;\d-[0-9A-Za-z#]$`)

// doiGoesOnRE matches what follows a DOI that doiScanRE cut short: a
// "<130:DNF>" group, or a percent-encoded parenthesis in a link.
var doiGoesOnRE = regexp.MustCompile(`^(?:(?:<|&lt;|%3[Cc])\d+(?::|%3[Aa])|%2[89])`)

// arxivFilenamePattern matches an arXiv ID in a staged filename such as
// "arxiv-2301.08745.pdf". The literal "arxiv" token is REQUIRED: a bare
// "2301.08745" in a filename is not evidence of an arXiv paper, and inventing
// an identifier is worse than reporting none. Accepts the separators that
// appear in practice (space, ':', '.', '_', '-') and both ID generations, the
// same two forms arxivURLPattern and arxivExtraPattern already accept.
var arxivFilenamePattern = regexp.MustCompile(`(?i)arxiv[\s:._-]*([a-z-]+/[0-9]{7}|[0-9]{4}\.[0-9]{4,5})(?:v[0-9]+)?`)

const (
	scanHeadBytes = 2 << 20   // bytes scanned from the head of each PDF for an embedded DOI
	scanTailBytes = 512 << 10 // bytes scanned from the tail (XMP/Info often live near the trailer)

	// Decompression is deliberately bounded: import scan must remain a cheap
	// preflight even when handed a hostile or unusually large PDF.
	pdfCompressedScanBytes = 64 << 20
	pdfMaxFlateStreams     = 128
	pdfMaxFlateStreamBytes = 4 << 20
	pdfMaxFlateOutputBytes = 8 << 20
)

// test seams for inflatePDFStream: allow tests to observe construction and Close
// calls without changing behavior when not overridden.
var inflateZlibReader = func(r io.Reader) (io.ReadCloser, error) {
	return zlib.NewReader(r)
}

var inflateFlateReader = func(r io.Reader) io.ReadCloser {
	return flate.NewReader(r)
}

type scanResult struct {
	File      string `json:"file"`
	DOI       string `json:"doi,omitempty"`
	DOISource string `json:"doi_source"` // filename | content | none
	Status    string `json:"status"`     // new | duplicate | attach_candidate | unidentified
	ItemKey   string `json:"item_key,omitempty"`
	Title     string `json:"title,omitempty"`
	// sameFile marks a duplicate found by its content: the library stores
	// these very bytes.
	sameFile bool
}

func newImportScanCmd(flags *rootFlags) *cobra.Command {
	var (
		flagResolve bool
		flagLimit   int
	)
	cmd := &cobra.Command{
		Use:   "scan <dir>",
		Short: "Triage a folder of PDFs against your library (read-only): new vs duplicate vs attach-candidate",
		Long: `Scan a directory of PDFs and classify each against your synced library WITHOUT
importing anything. For each PDF it extracts a DOI (from the filename, then the
file's embedded metadata) and reports:

  duplicate         the DOI already belongs to an item in your library, or
                    the library stores this same file
  attach_candidate  matches an item you have that is missing its PDF
  new               not in your library (use 'import doi <DOI>' to add it)
  unidentified      no DOI found (rename the file with its DOI, or add it in Zotero)

This complements Zotero's "Retrieve Metadata for PDF": it makes the library-aware
decision the GUI does not — which PDFs to import, which are duplicates, and which
complete items you already have. It never writes; hand the actual import and file
attach to Zotero.

DOI extraction is dependency-free. It reads the filename, the PDF's Info/XMP
metadata, and bounded Flate-decoded streams, and prefers the article's own DOI
(metadata, then a labelled DOI in the text) over DOIs in reference links. Text
drawn with hex-encoded glyphs and scanned PDFs may report "unidentified".`,
		Example: `  zotio import scan ~/Downloads/papers
  zotio import scan ~/Downloads/papers --resolve --json`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			pdfs, err := listPDFs(args[0], flagLimit)
			if err != nil {
				return err
			}

			db, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if db == nil {
				// Without a mirror every DOI would read as "new", which is
				// the opposite of the duplicate triage the caller asked for.
				// Central preflight refuses this through the capability
				// registry; this covers callers that bypass it.
				return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "import scan", preconditionSyncedStore,
					"no synced local library to classify PDFs against",
					remediationFor(cmd.Context(), flags, preconditionSyncedStore))
			}
			if err := db.DB().PingContext(cmd.Context()); err != nil {
				_ = db.Close()
				return fmt.Errorf("opening local database: %w", err)
			}
			defer db.Close()
			ready, detail, err := importItemsMirrorReady(cmd.Context(), db)
			if err != nil {
				return err
			}
			if !ready {
				return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "import scan", preconditionSyncedStore,
					detail, importItemsMirrorRemediation())
			}

			idx, err := buildLibraryDOIIndex(cmd.Context(), db)
			if err != nil {
				return finishScanReport(cmd, nil, 0, args[0], []string{fmt.Sprintf("indexing library DOI and PDF attachments: %v", err)}, flags)
			}

			var httpClient *http.Client
			if flagResolve {
				httpClient = &http.Client{Timeout: 15 * time.Second}
			}

			results := make([]scanResult, 0, len(pdfs))
			var warnings []string
			for _, path := range pdfs {
				result, err := classifyPDFWithErr(cmd.Context(), path, idx, httpClient)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("reading PDF %s: %v", path, err))
					continue
				}
				results = append(results, result)
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			return finishScanReport(cmd, results, len(pdfs), args[0], warnings, flags)
		},
	}
	cmd.Flags().BoolVar(&flagResolve, "resolve", false, "Fetch titles for 'new' PDFs from CrossRef, then DataCite (network)")
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Scan at most N PDFs (0 = no limit)")
	return cmd
}

func listPDFs(dir string, limit int) ([]string, error) {
	pdfs, _, err := listPDFsLimited(dir, limit)
	return pdfs, err
}

// listPDFsLimited lists the PDFs directly inside dir, at most limit of them
// (0 = no limit). truncated reports that more PDFs existed than were returned.
func listPDFsLimited(dir string, limit int) (pdfs []string, truncated bool, err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, false, usageErr(fmt.Errorf("reading %s: %w", dir, err))
	}
	if info.Mode().IsRegular() {
		return nil, false, usageErr(fmt.Errorf("import scan expects a directory; for a single file use: %s", renderFollowUpCommand("", shellQuotePath, commandText("import pdf"), commandValue(dir))))
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", dir, err)
	}
	for _, e := range entries {
		// macOS keeps a file's metadata in "._name" on volumes that cannot.
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".pdf") || strings.HasPrefix(e.Name(), "._") {
			continue
		}
		if limit > 0 && len(pdfs) >= limit {
			return pdfs, true, nil
		}
		pdfs = append(pdfs, filepath.Join(dir, e.Name()))
	}
	return pdfs, false, nil
}

// importItemsMirrorReady reports whether the mirror holds a completed items
// pass, the only data DOI classification reads. The shared synced_store
// precondition accepts a checkpoint for any resource, so after
// `sync --resources collections` every DOI would classify as new and an
// applied manifest would duplicate the library. A completed pass clears the
// resume cursor; a cursor left beside a library-version stamp is an
// interrupted incremental pass over an earlier completed one, which still
// mirrors every item. A completed empty items pass is a valid mirror.
func importItemsMirrorReady(ctx context.Context, db *store.Store) (bool, string, error) {
	cursor, _, lastSynced, _, err := db.GetSyncResumeStateContext(ctx, "items")
	if err != nil && !syncHintMissingTable(err) {
		return false, "", fmt.Errorf("reading items sync checkpoint: %w", err)
	}
	if err != nil || lastSynced.IsZero() {
		return false, "local store has no items sync checkpoint, so every DOI would classify as new", nil
	}
	if cursor == "" {
		return true, "", nil
	}
	_, source, err := db.StoredLibraryVersionContext(ctx, "items")
	if err != nil {
		return false, "", fmt.Errorf("reading items library-version checkpoint: %w", err)
	}
	if source == "" {
		return false, "the initial items sync has not finished, so DOIs of unsynced items would classify as new", nil
	}
	return true, "", nil
}

func importItemsMirrorRemediation() []string {
	return []string{
		"Run 'zotio sync --resources items' to finish mirroring library items, then retry.",
		"If this is a group library, pass --group <id> or set ZOTERO_GROUP before syncing and retrying.",
	}
}

type libItem struct {
	key    string
	title  string
	hasPDF bool
}

type libraryDOIIndex struct {
	byDOI map[string]libItem // key: lowercased DOI
	// byMD5 finds a stored PDF by its content: every item it belongs to, or
	// the attachment itself when it stands alone. A book or a scan has no DOI
	// to be recognized by on the next pass over its folder. The last entry
	// stands for the file.
	byMD5 map[string][]libItem
}

func buildLibraryDOIIndex(ctx context.Context, db *store.Store) (libraryDOIIndex, error) {
	idx := libraryDOIIndex{byDOI: map[string]libItem{}, byMD5: map[string][]libItem{}}
	items, err := db.QueryItemsContext(ctx, store.ItemQuery{TopOnly: true})
	if err != nil {
		return idx, err
	}
	withPDF, owners, err := itemsWithPDFSet(ctx, db)
	if err != nil {
		return idx, fmt.Errorf("indexing PDF attachments: %w", err)
	}
	titles := map[string]string{}
	// Of several items with one DOI, the one that has a PDF stands for the
	// work: a PDF must not be attached beside it.
	add := func(index map[string]libItem, doi string, item libItem) {
		doi = strings.ToLower(doi)
		if prior, ok := index[doi]; !ok || item.hasPDF && !prior.hasPDF {
			index[doi] = item
		}
	}
	byArxiv := map[string]libItem{}
	for _, raw := range items {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		data, ok := obj["data"].(map[string]any)
		if !ok {
			continue
		}
		rawDOI, _ := stringValue(data["DOI"])
		doi := normalizeDOI(rawDOI)
		if doi == "" {
			extra, _ := stringValue(data["extra"])
			doi = extraDOI(extra)
		}
		key, _ := stringValue(data["key"])
		if key == "" {
			key, _ = stringValue(obj["key"])
		}
		title, _ := stringValue(data["title"])
		titles[key] = title
		// An arXiv PDF is identified by arXiv's own DOI, which few items hold.
		arxivID := ownArxivID(obj)
		if doi == "" && arxivID == "" {
			continue
		}
		item := libItem{key: key, title: title, hasPDF: withPDF[key]}
		if doi != "" {
			add(idx.byDOI, doi, item)
		}
		if arxivID != "" {
			add(byArxiv, arxivSelfDOICanonicalPrefix+arxivID, item)
		}
	}
	for sum, keys := range owners {
		for _, key := range keys {
			idx.byMD5[sum] = append(idx.byMD5[sum], libItem{key: key, title: titles[key], hasPDF: true})
		}
	}
	// An item that holds the DOI itself comes before one that names the paper.
	for doi, item := range byArxiv {
		if _, ok := idx.byDOI[doi]; !ok {
			idx.byDOI[doi] = item
		}
	}
	return idx, nil
}

// itemsWithPDFSet returns the set of parent item keys that have a live PDF
// attachment, and for the MD5 of each stored PDF the keys of its parents. One
// attachment without a parent can come first; it counts only when alone.
func itemsWithPDFSet(ctx context.Context, db *store.Store) (map[string]bool, map[string][]string, error) {
	set, owners := map[string]bool{}, map[string][]string{}
	atts, err := db.QueryItemsContext(ctx, store.ItemQuery{ItemType: "attachment"})
	if err != nil {
		return nil, nil, err
	}
	for _, raw := range atts {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		data, ok := obj["data"].(map[string]any)
		if !ok {
			continue
		}
		if ct, _ := stringValue(data["contentType"]); ct != "application/pdf" {
			continue
		}
		parent, _ := stringValue(data["parentItem"])
		if parent != "" {
			set[parent] = true
		}
		if sum, _ := stringValue(data["md5"]); sum != "" {
			sum = strings.ToLower(sum)
			if parent != "" {
				owners[sum] = append(owners[sum], parent)
			} else if key, _ := stringValue(data["key"]); key != "" && owners[sum] == nil {
				owners[sum] = []string{key}
			}
		}
	}
	return set, owners, nil
}

// storedFile returns the item that already stores the file at path, or none.
// Several items can store the same bytes; prefer names the one to report.
func (idx libraryDOIIndex) storedFile(path, prefer string) (libItem, error) {
	if len(idx.byMD5) == 0 {
		return libItem{}, nil
	}
	sum, err := fileMD5(path)
	if err != nil {
		return libItem{}, err
	}
	var stored libItem
	for _, stored = range idx.byMD5[sum] {
		if stored.key == prefer {
			break
		}
	}
	return stored, nil
}

func classifyPDF(ctx context.Context, path string, idx libraryDOIIndex, httpClient *http.Client) scanResult {
	res, err := classifyPDFWithErr(ctx, path, idx, httpClient)
	if err != nil {
		return scanResult{File: filepath.Base(path), DOISource: "none", Status: "unidentified"}
	}
	return res
}

func classifyPDFWithErr(ctx context.Context, path string, idx libraryDOIIndex, httpClient *http.Client) (scanResult, error) {
	res := scanResult{File: filepath.Base(path)}
	var err error
	res.DOI, res.DOISource, err = extractPDFDOI(path)
	if err != nil {
		return res, err
	}
	owner, known := idx.byDOI[strings.ToLower(res.DOI)]
	if known && !owner.hasPDF {
		// Another item can store these bytes; this one still lacks them.
		res.Status, res.ItemKey, res.Title = "attach_candidate", owner.key, owner.title
		return res, nil
	}
	// A DOI match alone cannot tell --on-duplicate attach whether this is
	// another document or the very file the item already stores.
	same, err := idx.storedFile(path, owner.key)
	if err != nil && !known {
		return res, err // a known DOI stays a duplicate without the digest
	}
	if !known {
		owner = same
	}
	if owner.key != "" {
		res.Status, res.ItemKey, res.Title, res.sameFile = "duplicate", owner.key, owner.title, same.key == owner.key
		return res, nil
	}
	if res.DOI == "" {
		res.Status = "unidentified"
		return res, nil
	}
	res.Status = "new"
	if httpClient != nil {
		// Same registry-agnostic resolution the manifest uses, so a directory
		// scan and the manifest it produces agree on an arXiv PDF's title
		// instead of resolving the item but showing no title for it.
		if item, err := fetchDOIItemWithCache(ctx, httpClient, res.DOI, nil); err == nil {
			res.Title = importDOITitle(item, res.DOI)
		}
	}
	return res, nil
}

// extractPDFDOI finds the PDF's own DOI: first in the filename, then in its
// content. A scholarly PDF carries many DOIs (its own, plus one per linked
// reference), so content candidates are ranked rather than taken first-found;
// see pdfDOIPicker. It intentionally does not attempt full PDF text extraction:
// bounded Flate decoding plus literal-string joining is enough for the
// DOI-bearing streams of ordinary scholarly PDFs and keeps this preflight
// dependency-free. Text drawn with hex-encoded (CID) glyph strings stays
// unreadable here.
func extractPDFDOI(path string) (doi, source string, err error) {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	decoded := decodeIdentifierFilename(base)
	if d := doiFromBytes([]byte(decoded)); d != "" {
		return d, "filename", nil
	}
	// No DOI in the name, but an arXiv ID in it names a paper just as
	// precisely, and every arXiv paper has a DataCite self-DOI. Deriving that
	// DOI hands the rest to the existing pipeline rather than adding a second
	// resolution path for the same paper.
	if d := arxivSelfDOIFromFilename(decoded); d != "" {
		return d, "filename", nil
	}
	if d := springerDOIFromFilename(decoded); d != "" {
		return d, "filename", nil
	}
	raw, err := pdfScanBytes(path)
	if err != nil {
		return "", "none", err
	}
	data, err := readPDFHead(path)
	if err != nil {
		return "", "none", err
	}
	outside := pdfOutsideStreams(raw)
	file := indexPDF(data)
	var picker pdfDOIPicker
	picker.scanMetadata(file, raw, outside)
	if picker.own() == "" && !picker.scanFrontPage(file, outside) {
		// No readable page tree: fall back to file order.
		pdfForEachStream(data, picker.scanStream)
		picker.scanBytes(outside, pdfDOIRankLink)
	}
	if doi := picker.own(); doi != "" {
		return doi, "content", nil
	}
	return "", "none", nil
}

// springerFilenamePattern matches Springer's legacy article IDs ("BF03392100"),
// which Springer serves as the download filename. Every one of them is a
// 10.1007 DOI suffix.
var springerFilenamePattern = regexp.MustCompile(`(?i)^(BF\d{8})$`)

func springerDOIFromFilename(name string) string {
	m := springerFilenamePattern.FindStringSubmatch(strings.TrimSpace(name))
	if len(m) < 2 {
		return ""
	}
	return "10.1007/" + strings.ToUpper(m[1])
}

// A DOI's rank by where it was found, best first. A PDF's own DOI lives in its
// Info dictionary or XMP packet, and is printed labelled on its first page;
// cited works appear in the reference list and as link annotations.
const (
	pdfDOIRankMetadata = iota
	pdfDOIRankCrossmark
	pdfDOIRankLabelled
	pdfDOIRankBare
	pdfDOIRankLink
	pdfDOIRankNone
)

const (
	pdfDOIContextBytes = 256
	pdfMaxDOIs         = 5_000
)

var (
	// Info "/doi (…)", XMP prism:doi / pdfx:doi / crossmark:DOI, a
	// dc:identifier written as "doi:…", Wiley's WPS-ARTICLEDOI, and an Info
	// subject that ends in the citation ("J. Things, 12 (2020) 1. doi:…").
	pdfDOIMetadataContext = regexp.MustCompile(`(?i)(?:/(?:doi|WPS-ARTICLEDOI)\s*\(\s*|(?:prism|prism2_1|pdfx|crossmark):(?:doi|WPS-ARTICLEDOI)\s*>\s*|<rdf:li>\s*doi:\s*|<dc:identifier>\s*doi:\s*|/Subject\s*\((?:[^()]|\([^()]*\))*\bdoi:?\s*)(?:(?:https?://)?(?:dx\.)?doi\.org/)?$`)
	// The "check for updates" button, which names the article itself.
	pdfDOICrossmarkContext = regexp.MustCompile(`(?i)crossmark\.crossref\.org/dialog/?\?doi=$`)
	// A link annotation target. Publishers link every reference this way.
	pdfDOILinkContext = regexp.MustCompile(`(?i)/uri\s*\([^)]*$`)
	// "doi:", "DOI ", "doi.org/" printed in text.
	pdfDOILabelContext = regexp.MustCompile(`(?i)(?:\bdoi\s*[:.]?\s*|doi\.org/)$`)
)

// pdfDOIPicker keeps the best-ranked DOI seen so far; within a rank the first
// one wins. Text from a page's reference heading on is never read: a paper
// without a DOI of its own would otherwise be filed as the first work it cites.
type pdfDOIPicker struct {
	best       string
	rank       int
	init       bool
	references bool // a reference list was seen
	// other is set when links, or Crossmark buttons, name more than one DOI, so
	// none of them can be told apart as the paper's own.
	other bool
	// seen counts the DOIs examined; a real paper cites some hundreds, and
	// ranking one runs several expressions over its context.
	seen int
}

// own returns the paper's own DOI, or "" when nothing says which one it is.
// A DOI that only a link names is the paper's own only if it is the single
// linked DOI and the readable text has no reference list it could belong to.
func (p *pdfDOIPicker) own() string {
	if p.init && (p.rank == pdfDOIRankLink && p.references ||
		p.other && (p.rank == pdfDOIRankLink || p.rank == pdfDOIRankCrossmark)) {
		return ""
	}
	return p.best
}

// pdfReferenceHeadingRE matches a reference-list heading once its spaces are
// removed (kerned small capitals split the word). Running text also ends lines
// on these words, but in lower case or with a full stop.
var pdfReferenceHeadingRE = regexp.MustCompile(`^(?:\d{1,2}\.?|[IVX]+\.)?(?:R(?i:eferences(?:andnotes|cited)?|eferencelist)|N(?i:otesandreferences)|B(?i:ibliography)|L(?i:iterature?cited|iteratur|iteraturverzeichnis)|W(?i:orkscited)|F(?i:urtherreading)|(?:Referencias|REFERENCIAS)):?$`)

// pdfReferenceListStart returns the offset of the reference-list heading in
// page text, or -1.
func pdfReferenceListStart(text []byte) int {
	offset := 0
	var capital []byte // a line of one capital: small capitals change the font after it
	for line := range bytes.Lines(text) {
		if len(line) < 80 {
			word := bytes.Join(bytes.Fields(line), nil)
			if pdfReferenceHeadingRE.Match(word) || pdfReferenceHeadingRE.Match(append(capital, word...)) {
				return offset
			}
			capital = nil
			if len(word) == 1 && word[0] >= 'A' && word[0] <= 'Z' {
				capital = word
			}
		}
		offset += len(line)
	}
	return -1
}

// pdfTextShowOperatorRE matches a text-showing operator applied to its
// operand: a string before Tj, or an array before TJ. "Tj" inside a string
// (a URI ending in it) is not followed by its own operand's closer.
var pdfTextShowOperatorRE = regexp.MustCompile(`\)[ \t\r\n\f\x00]*Tj|\][ \t\r\n\f\x00]*TJ`)

// scanStream scans one stream's content. A content stream splits text into
// literal strings ("[(DOI: 10.1002/1)-20(4651858)]TJ"), so a DOI is only whole
// once those strings are joined. Only a page content stream is joined: an
// object stream holds dictionaries whose strings (a link's /URI) must keep
// their context to be ranked as links.
func (p *pdfDOIPicker) scanStream(dict, data []byte) {
	if p.seen >= pdfMaxDOIs {
		return
	}
	// A page may spread one text object over several /Contents streams, so
	// any non-object stream that shows text is joined.
	contentStream := !bytes.Contains(dict, []byte("/ObjStm")) && !bytes.Contains(dict, []byte("/XRef")) &&
		(bytes.Contains(data, []byte("Tj")) || bytes.Contains(data, []byte("TJ"))) && pdfTextShowOperatorRE.Match(data)
	if !contentStream {
		p.scanBytes(data, pdfDOIRankLink)
		return
	}
	if p.references {
		return // the reference list may go on
	}
	text := pdfLiteralText(data)
	if start := pdfReferenceListStart(text); start >= 0 {
		text, p.references = text[:start], true
	}
	p.scanBytes(text, pdfDOIRankBare)
}

// pdfUnescape undoes the escapes a DOI can carry in a literal string, as in
// "/doi (10.1016/S0140-6736\(20\)30183-5)" or its octal form "\05020\051".
func pdfUnescape(data []byte) []byte {
	at := bytes.IndexByte(data, '\\')
	if at < 0 {
		return data
	}
	out := make([]byte, 0, len(data))
	for ; at >= 0; at = bytes.IndexByte(data, '\\') {
		out = append(out, data[:at]...)
		data = data[at+1:]
		if c, size := pdfOctal(data); size > 0 {
			out, data = append(out, c), data[size:]
		} else if len(data) == 0 || data[0] != '(' && data[0] != ')' {
			out = append(out, '\\')
		}
	}
	return append(out, data...)
}

// pdfOctal reads the one to three octal digits of a "\ddd" escape.
func pdfOctal(data []byte) (c byte, size int) {
	for size < min(len(data), 3) && data[size] >= '0' && data[size] <= '7' {
		c = c<<3 | (data[size] - '0')
		size++
	}
	return c, size
}

// scanBytes offers every DOI in data whose rank is worst or better.
func (p *pdfDOIPicker) scanBytes(data []byte, worst int) {
	if !p.init {
		p.rank, p.init = pdfDOIRankNone, true
	}
	if p.seen >= pdfMaxDOIs {
		return
	}
	data = pdfUnescape(data)
	for _, loc := range doiScanRE.FindAllIndex(data, pdfMaxDOIs-p.seen) {
		p.seen++
		from := loc[0] - pdfDOIContextBytes
		if from < 0 {
			from = 0
		}
		rank := pdfDOIRankOf(data[from:loc[0]])
		if rank > worst || rank > p.rank || rank == p.rank && rank != pdfDOIRankLink && rank != pdfDOIRankCrossmark {
			continue
		}
		if doiGoesOnRE.Match(data[loc[1]:min(len(data), loc[1]+16)]) {
			continue
		}
		candidate := cleanDOICandidate(string(data[loc[0]:loc[1]]))
		if rank == pdfDOIRankLink && !pdfLinkIsDOIResolver(data[from:loc[0]]) {
			// A publisher link can carry a landing-page path after the DOI
			// ("…/doi/10.1002/cpp.1776/full"). A resolver link's path is the
			// DOI itself, so it is kept whole.
			candidate = trimDOIURLSuffix(candidate)
		}
		switch {
		case candidate == "" || strings.Contains(strings.ToUpper(candidate), "/(ISSN)"):
			// Wiley's DOI of a whole journal.
		case rank < p.rank:
			p.best, p.rank, p.other = candidate, rank, false
		case !strings.EqualFold(candidate, p.best):
			p.other = true
		}
	}
}

// pdfPayloadStart skips the line end after a "stream" keyword.
func pdfPayloadStart(data []byte, at int) int {
	if at < len(data) && data[at] == '\r' {
		at++
	}
	if at < len(data) && data[at] == '\n' {
		at++
	}
	return at
}

// pdfOutsideStreams drops the stream payloads from raw PDF bytes; those are
// read with their context.
func pdfOutsideStreams(raw []byte) []byte {
	var out []byte
	for {
		start := 0
		for {
			rel := bytes.Index(raw[start:], []byte("stream"))
			if rel < 0 {
				return append(out, raw...)
			}
			start += rel
			if pdfEndsWithDictClose(raw[max(start-pdfDictCloseWindow, 0):start]) {
				break
			}
			start += len("stream")
		}
		dict := raw[max(bytes.LastIndex(raw[:start], []byte("<<")), 0):start]
		end, ok := pdfStreamEnd(raw, dict, pdfPayloadStart(raw, start+len("stream")))
		if !ok {
			return append(out, raw...)
		}
		out = append(out, raw[:start]...)
		raw = raw[end:]
	}
}

// pdfLinkIsDOIResolver reports whether the link URL that precedes a DOI points
// at the DOI resolver, judged by its hostname (a port or a proxy suffix does
// not change that).
func pdfLinkIsDOIResolver(before []byte) bool {
	open := bytes.LastIndexByte(before, '(')
	if open < 0 {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(string(before[open+1:])))
	return err == nil && isDOIResolverHost(parsed.Hostname())
}

func pdfDOIRankOf(before []byte) int {
	// Each context below holds one of these words, and most text holds none.
	if lower := bytes.ToLower(before); !bytes.Contains(lower, []byte("doi")) && !bytes.Contains(lower, []byte("/uri")) {
		return pdfDOIRankBare
	}
	switch {
	case pdfDOIMetadataContext.Match(before):
		return pdfDOIRankMetadata
	case pdfDOICrossmarkContext.Match(before):
		return pdfDOIRankCrossmark
	case pdfDOILinkContext.Match(before):
		return pdfDOIRankLink
	case pdfDOILabelContext.Match(before):
		return pdfDOIRankLabelled
	default:
		return pdfDOIRankBare
	}
}

// pdfLiteralText joins the literal strings of a content stream. Strings in
// one TJ array are glued (a large negative kern reads as a space); strings
// separated by an operator are put on separate lines.
func pdfLiteralText(data []byte) []byte {
	var out []byte
	gapStart := -1
	for i := 0; i < len(data); i++ {
		if data[i] != '(' {
			continue
		}
		if gapStart >= 0 && !pdfDOIContinues(out, data[i+1:]) {
			out = append(out, pdfLiteralGapSeparator(data[gapStart:i])...)
		}
		depth := 1
		j := i + 1
		for ; j < len(data) && depth > 0; j++ {
			c := data[j]
			switch c {
			case '\\':
				if j+1 < len(data) {
					j++
					if code, size := pdfOctal(data[j:]); size > 0 {
						out = append(out, code)
						j += size - 1
						continue
					}
					switch data[j] {
					case 'n', 'r':
						out = append(out, '\n')
					case 't':
						out = append(out, ' ')
					default:
						out = append(out, data[j])
					}
				}
				continue
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					continue
				}
			}
			out = append(out, c)
		}
		i = j - 1
		gapStart = j
	}
	return out
}

var pdfDOIStartRE = regexp.MustCompile(`\b10\.\d{4,9}(/?)$`)

// pdfDOIContinues reports whether text ends in a DOI that is cut at its slash
// and next goes on with it. A font change there ("10.3390", "/", "math8060890")
// puts an operator between the parts.
func pdfDOIContinues(text, next []byte) bool {
	m := pdfDOIStartRE.FindSubmatch(text[max(len(text)-16, 0):])
	return m != nil && len(next) > 0 && (len(m[1]) == 0) == (next[0] == '/') && !isPDFSpace(next[0])
}

func pdfLiteralGapSeparator(gap []byte) string {
	for _, c := range gap {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '\'' || c == '"' {
			return "\n"
		}
	}
	for _, field := range strings.Fields(string(gap)) {
		if n, err := strconv.ParseFloat(field, 64); err == nil && n <= -200 {
			return " "
		}
	}
	return ""
}

// doiURLSuffixPattern matches the publisher landing-page path that a link
// target can append after the DOI ("10.1002/cpp.1776/full").
var doiURLSuffixPattern = regexp.MustCompile(`(?i)/(?:full|abstract|pdf|epdf|pdfdirect|fulltext|html|summary|references)$`)

// trimDOIURLSuffix drops one landing-page path from a DOI taken from a link
// URL. It is never applied to a DOI from a filename or metadata, where such
// an ending can be part of the identifier.
func trimDOIURLSuffix(doi string) string {
	if loc := doiURLSuffixPattern.FindStringIndex(doi); loc != nil && strings.Contains(doi[:loc[0]], "/") {
		return doi[:loc[0]]
	}
	return doi
}

// cleanDOICandidate turns a raw DOI match into a DOI. A ')' with no opener
// before it ends a PDF literal string, so whatever follows it ("Tj", a kern
// and the next string) is content-stream syntax, not DOI.
func cleanDOICandidate(m string) string {
	depth := 0
	for i := 0; i < len(m); i++ {
		switch m[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				m = m[:i]
			} else {
				depth--
			}
		}
	}
	doi := trimUnbalancedClosers(normalizeDOI(m))
	if strings.Contains(strings.ToUpper(doi), "/(SICI)") && !siciEndRE.MatchString(doi) {
		return "" // cut short
	}
	if slash := strings.IndexByte(doi, '/'); slash >= 0 {
		doi = doi[:slash+1] + strings.TrimLeft(doi[slash+1:], "/")
	}
	doi = strings.TrimRight(doi, ".,;:")
	if _, suffix, _ := strings.Cut(doi, "/"); !strings.ContainsFunc(suffix, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
		return ""
	}
	return doi
}

// decodeIdentifierFilename turns a staged filename back into the identifier it
// encodes. A filename cannot contain '/', so tools that stage papers by
// identifier percent-encode it (papio writes
// "10.47205%2Fjdss.2023%284-ii%2934.pdf").
//
// Decoding only %2F was not enough: '%' is outside doiScanRE's character class,
// so a surviving "%28" ended the match early and
// "10.47205/jdss.2023(4-ii)34" was looked up as "10.47205/jdss.2023", which
// 404s at both registries even though the full DOI resolves. Parentheses are
// legal in a DOI suffix. See dev/field-report-2026-08-22-papio-round2.md.
//
// An invalid escape means the name was not percent-encoded after all, so fall
// back to the narrow slash decoding rather than returning the name unusable.
// The Unicode division slashes are the other convention for the same problem.
func decodeIdentifierFilename(base string) string {
	base = strings.NewReplacer("\u2044", "/", "\u2215", "/").Replace(base)
	if unescaped, err := url.PathUnescape(base); err == nil {
		return unescaped
	}
	return strings.NewReplacer("%2F", "/", "%2f", "/").Replace(base)
}

// arxivSelfDOIFromFilename derives an arXiv paper's DataCite self-DOI from a
// staged filename such as "arxiv-2301.08745.pdf". Returning a DOI rather than a
// bare arXiv ID lets DataCite resolution and the arXiv field mapping in
// import_datacite.go handle it unchanged.
func arxivSelfDOIFromFilename(name string) string {
	m := arxivFilenamePattern.FindStringSubmatch(name)
	if len(m) < 2 {
		return ""
	}
	id := normalizeArxivID(m[1])
	if id == "" {
		return ""
	}
	return arxivSelfDOICanonicalPrefix + id
}

// trimUnbalancedClosers drops trailing brackets that belong to the surrounding
// prose rather than to the DOI, as in "as reported (see 10.1000/foo)". A closer
// with a matching opener inside the match is part of the DOI itself
// ("10.1000/ends(x)"), so it is kept: dropping it produced an unbalanced,
// non-existent DOI.
func trimUnbalancedClosers(doi string) string {
	for len(doi) > 0 {
		last := doi[len(doi)-1]
		var open byte
		switch last {
		case ')':
			open = '('
		case ']':
			open = '['
		case '}':
			open = '{'
		default:
			return doi
		}
		if strings.Count(doi, string(open)) >= strings.Count(doi, string(last)) {
			return doi
		}
		doi = doi[:len(doi)-1]
	}
	return doi
}

func doiFromBytes(data []byte) string {
	loc := doiScanRE.FindIndex(data)
	if loc == nil || doiGoesOnRE.Match(data[loc[1]:min(len(data), loc[1]+16)]) {
		return ""
	}
	return cleanDOICandidate(string(data[loc[0]:loc[1]]))
}

// pdfForEachStream calls visit, in file order, with every bounded stream it
// can read: Flate streams inflated, unfiltered streams as stored. Streams in
// other encodings (images, fonts) are skipped.
func pdfForEachStream(data []byte, visit func(dict, content []byte)) {
	streams, decodedBytes := 0, 0
	for searchFrom := 0; searchFrom < len(data) && streams < pdfMaxFlateStreams && decodedBytes < pdfMaxDecodedBytes; {
		rel := bytes.Index(data[searchFrom:], []byte("stream"))
		if rel < 0 {
			break
		}
		streamStart := searchFrom + rel + len("stream")
		// A stream keyword follows its dictionary's ">>". Anything else is
		// "endstream" or the word inside some content.
		if !pdfEndsWithDictClose(data[searchFrom : searchFrom+rel]) {
			searchFrom = streamStart
			continue
		}
		dictStart := bytes.LastIndex(data[searchFrom:searchFrom+rel], []byte("<<"))
		if dictStart < 0 {
			searchFrom = streamStart
			continue
		}
		dict := data[searchFrom+dictStart : searchFrom+rel]
		flate := bytes.Contains(dict, []byte("FlateDecode"))
		if !flate && bytes.Contains(dict, []byte("/Filter")) {
			searchFrom = streamStart
			continue
		}
		streamStart = pdfPayloadStart(data, streamStart)
		streamEnd, ok := pdfStreamEnd(data, dict, streamStart)
		if !ok {
			break
		}
		if streamEnd-streamStart > pdfMaxFlateStreamBytes {
			searchFrom = streamEnd
			continue
		}
		if !flate {
			visit(dict, data[streamStart:streamEnd])
		} else {
			streams++
			if decoded := inflatePDFStream(data[streamStart:streamEnd]); len(decoded) > 0 {
				decodedBytes += len(decoded)
				visit(dict, decoded)
			}
		}
		searchFrom = streamEnd + len("endstream")
	}
}

// readPDFHead reads a file up to pdfCompressedScanBytes.
func readPDFHead(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, pdfCompressedScanBytes))
	if err != nil {
		return nil, fmt.Errorf("reading compressed streams: %w", err)
	}
	return data, nil
}

// pdfDictCloseWindow is how far before a "stream" keyword its dictionary's end
// is looked for.
const pdfDictCloseWindow = 1024

// pdfWhitespace is the PDF whitespace set, which includes NUL.
const pdfWhitespace = " \t\r\n\f\x00"

// pdfEndsWithDictClose reports whether the bytes before a "stream" keyword end
// with a dictionary's ">>", allowing the whitespace and comments PDF permits
// between them. The keyword itself must be a token: on its line it may follow
// only whitespace or the ">>", and never sit inside a comment.
func pdfEndsWithDictClose(before []byte) bool {
	line := before[bytes.LastIndexAny(before, "\r\n")+1:]
	if pdfCommentStart(line) >= 0 {
		return false
	}
	if keywordLine := bytes.Trim(line, pdfWhitespace); len(keywordLine) > 0 && !bytes.HasSuffix(keywordLine, []byte(">>")) {
		return false
	}
	for {
		before = bytes.TrimRight(before, pdfWhitespace)
		if bytes.HasSuffix(before, []byte(">>")) {
			return true
		}
		lineStart := bytes.LastIndexAny(before, "\r\n") + 1
		comment := pdfCommentStart(before[lineStart:])
		if comment < 0 {
			return false
		}
		before = before[:lineStart+comment]
	}
}

// pdfCommentStart returns the index of the '%' that opens a comment on one
// line, or -1. A '%' inside a literal string ("(50%)") opens no comment.
func pdfCommentStart(line []byte) int {
	depth := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if depth > 0 {
				i++
			}
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '%':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// pdfDirectLengthRE reads a stream's /Length when it is a number rather than
// an indirect reference ("/Length 12 0 R").
var pdfDirectLengthRE = regexp.MustCompile(`/Length\s+(\d+)(\s+\d+\s+R)?`)

// pdfStreamEnd finds where a stream's payload ends. The declared /Length is
// used when it is direct and lands on "endstream": a payload can contain that
// word itself (inside a text string), which a search would stop at.
func pdfStreamEnd(data, dict []byte, streamStart int) (int, bool) {
	if m := pdfDirectLengthRE.FindSubmatch(dict); m != nil && len(m[2]) == 0 {
		if n, err := strconv.Atoi(string(m[1])); err == nil && n >= 0 && n <= len(data)-streamStart {
			end := streamStart + n
			if bytes.HasPrefix(bytes.TrimLeft(data[end:], " \t\r\n\f\x00"), []byte("endstream")) {
				return end, true
			}
		}
	}
	endRel := bytes.Index(data[streamStart:], []byte("endstream"))
	if endRel < 0 {
		return 0, false
	}
	return streamStart + endRel, true
}

func inflatePDFStream(data []byte) []byte {
	// Try zlib first and close its reader before attempting flate, so a
	// successful zlib decompression does not abandon an unclosed flate reader.
	// Both readers wrap a bytes.Reader (heap buffers only), but closing
	// eagerly preserves the io.Closer contract.
	if zr, err := inflateZlibReader(bytes.NewReader(data)); err == nil {
		out, err := io.ReadAll(io.LimitReader(zr, pdfMaxFlateOutputBytes+1))
		_ = zr.Close()
		if err == nil && len(out) <= pdfMaxFlateOutputBytes {
			return out
		}
	}
	fr := inflateFlateReader(bytes.NewReader(data))
	out, err := io.ReadAll(io.LimitReader(fr, pdfMaxFlateOutputBytes+1))
	_ = fr.Close()
	if err == nil && len(out) <= pdfMaxFlateOutputBytes {
		return out
	}
	return nil
}

// pdfScanBytes returns the head and tail bytes of a file (where PDF XMP/Info
// metadata typically lives) without reading a potentially huge body into memory.
func pdfScanBytes(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stating: %w", err)
	}
	if fi.Size() <= scanHeadBytes+scanTailBytes {
		// Even the small-file path
		// reads through an explicit cap instead of unbounded io.ReadAll.
		data, err := io.ReadAll(io.LimitReader(f, scanHeadBytes+scanTailBytes+1))
		if err != nil {
			return nil, fmt.Errorf("reading: %w", err)
		}
		if int64(len(data)) > scanHeadBytes+scanTailBytes {
			return nil, fmt.Errorf("reading: file grew beyond scan cap")
		}
		return data, nil
	}
	head := make([]byte, scanHeadBytes)
	n, err := io.ReadFull(f, head)
	if err != nil {
		return nil, fmt.Errorf("reading head: %w", err)
	}
	out := head[:n]
	tail := make([]byte, scanTailBytes)
	if _, err := f.Seek(-scanTailBytes, io.SeekEnd); err != nil {
		return nil, fmt.Errorf("seeking tail: %w", err)
	}
	m, err := io.ReadFull(f, tail)
	if err != nil {
		return nil, fmt.Errorf("reading tail: %w", err)
	}
	return append(out, tail[:m]...), nil
}

type scanReport struct {
	Dir      string         `json:"dir"`
	Scanned  int            `json:"scanned"`
	Counts   map[string]int `json:"counts"`
	Results  []scanResult   `json:"results"`
	Warnings []string       `json:"warnings,omitempty"`
}

func finishScanReport(cmd *cobra.Command, results []scanResult, scanned int, dir string, warnings []string, flags *rootFlags) error {
	if err := printScanReport(cmd, results, scanned, dir, warnings, flags); err != nil {
		return err
	}
	if len(warnings) == 0 {
		return nil
	}
	if !flags.asJSON {
		for _, warning := range warnings {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", sanitizeForTerminal(warning))
		}
	}
	return degradedErr(fmt.Errorf("import scan: %d warnings; results incomplete", len(warnings)))
}

func printScanReport(cmd *cobra.Command, results []scanResult, scanned int, dir string, warnings []string, flags *rootFlags) error {
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
	}
	if flags.asJSON {
		data, err := json.Marshal(scanReport{
			Dir:      dir,
			Scanned:  scanned,
			Counts:   counts,
			Results:  results,
			Warnings: warnings,
		})
		if err != nil {
			return err
		}
		return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Scanned %d PDF(s) in %s: %s\n", scanned, sanitizeForTerminal(dir), summarizeCounts(counts))
	for _, r := range results {
		line := fmt.Sprintf("  [%s] %s", r.Status, r.File)
		switch r.Status {
		case "duplicate":
			line += fmt.Sprintf("  %s -> %s %q", r.DOI, r.ItemKey, r.Title)
		case "attach_candidate":
			line += fmt.Sprintf("  %s -> %s %q (item missing its PDF)", r.DOI, r.ItemKey, r.Title)
		case "new":
			line += "  " + r.DOI
			if r.Title != "" {
				line += fmt.Sprintf(" %q", r.Title)
			}
		case "unidentified":
			line += "  (no DOI in filename or embedded metadata)"
		}
		fmt.Fprintln(out, sanitizeForTerminal(line))
	}
	return nil
}
