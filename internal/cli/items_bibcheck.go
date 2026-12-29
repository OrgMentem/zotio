// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Add manuscript bibliography citekey checking.

package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// latexCiteShape says how a citation command takes its keys.
type latexCiteShape struct {
	multi    bool // biblatex multicite: repeated [pre][post]{keys} groups
	volume   bool // volcite family: {volume}[pages] comes before {keys}
	language bool // csquotes: {language} comes first
	// format marks \citename and its kin: [format]{field} must follow the key,
	// which tells them from unrelated macros of the same name.
	format bool
}

// TeX commands that cite, as items bibcheck reads them: from natbib, biblatex,
// csquotes, apacite and REVTeX. Starred forms match the same entry.
// Declarations such as \shortcites and \defcitealias cite nothing.
var latexCiteCommands = func() map[string]latexCiteShape {
	commands := map[string]latexCiteShape{}
	add := func(shape latexCiteShape, names string) {
		for _, name := range strings.Fields(names) {
			commands[name] = shape
		}
	}
	add(latexCiteShape{}, `cite Cite nocite citet Citet citep Citep citealt Citealt citealp Citealp
		citeauthor Citeauthor citefullauthor Citefullauthor citeyear citeyearpar citenum citetalias citepalias
		parencite Parencite footcite footcitetext textcite Textcite smartcite Smartcite autocite Autocite
		supercite fullcite footfullcite citetitle Citetitle citedate Citedate citeurl
		notecite Notecite pnotecite Pnotecite fnotecite
		textcquote blockcquote onlinecite
		citeA citeNP citeyearNP citeauthorNP fullciteA fullciteNP fullciteauthor
		shortcite shortciteA shortciteNP shortciteauthor`)
	add(latexCiteShape{format: true}, `citefield citelist citename`)
	add(latexCiteShape{language: true}, `foreigntextcquote hyphentextcquote foreignblockcquote
		hyphenblockcquote hybridblockcquote`)
	add(latexCiteShape{multi: true}, `cites Cites parencites Parencites footcites footcitetexts
		textcites Textcites smartcites Smartcites autocites Autocites supercites`)
	add(latexCiteShape{volume: true}, `volcite Volcite pvolcite Pvolcite fvolcite ftvolcite
		svolcite Svolcite tvolcite Tvolcite avolcite Avolcite`)
	add(latexCiteShape{multi: true, volume: true}, `volcites Volcites pvolcites Pvolcites fvolcites ftvolcites
		svolcites Svolcites tvolcites Tvolcites avolcites Avolcites`)
	return commands
}()

// csquotes environments that cite, as \begin{name}[pre][post]{key}.
var latexCiteEnvironments = map[string]latexCiteShape{
	"displaycquote":        {},
	"foreigndisplaycquote": {language: true},
	"hyphendisplaycquote":  {language: true},
}

// Quarto and pandoc-crossref labels, which share the @key syntax.
var markdownCrossRefRE = regexp.MustCompile(`^(?:(?:[Ff]ig|[Tt]bl|[Ss]ec|[Ee]q|[Ll]st)[-:]|(?:[Tt]hm|[Ll]em|[Cc]or|[Pp]rp|[Cc]nj|[Dd]ef|[Ee]xm|[Ee]xr|[Ss]ol|[Rr]em|[Aa]lg|[Nn]te|[Tt]ip|[Ww]rn|[Ii]mp|[Cc]au)-)`)

// Quote and list markers that can stand before a code fence.
var markdownContainerRE = regexp.MustCompile(`^(?:>[ \t]*|(?:[-*+]|(?:[0-9]+|#)[.)])[ \t]+)+`)

// A line that ends the paragraph an inline code span can wrap over.
var markdownBlockStartRE = regexp.MustCompile("^[ \t\r]*(?:$|[-*+>|#]|[0-9]+[.)][ \t]|```|~~~|:::)")

type bibcheckSummary struct {
	Total      int `json:"total"`
	OK         int `json:"ok"`
	Unknown    int `json:"unknown"`
	Ambiguous  int `json:"ambiguous"`
	Incomplete int `json:"incomplete,omitempty"`
}

type bibcheckLocation struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

type bibcheckOccurrence struct {
	CiteKey string
	File    string
	Line    int
	Format  string
	// ItemKey is set only for a Zotero Word/LibreOffice field citation that
	// names an item in the targeted library. CiteKey is then
	// "zotero:<ItemKey>", which bibcheckItemsByCiteKey indexes, so every
	// occurrence resolves through the one citekey path.
	ItemKey string
}

type bibcheckMatch struct {
	ItemKey string `json:"item_key"`
	Title   string `json:"title,omitempty"`
}

type bibcheckKeyResult struct {
	CiteKey     string          `json:"cite_key"`
	Status      string          `json:"status"`
	Occurrences int             `json:"occurrences"`
	ItemKey     string          `json:"item_key,omitempty"`
	Title       string          `json:"title,omitempty"`
	Matches     []bibcheckMatch `json:"matches,omitempty"`
	// Suggestions are the closest citekeys in the library to a key that
	// matched nothing. They are advisory and deliberately NOT Matches:
	// Matches means the library really holds those items under this key, and
	// folding a guess into it would report a broken citation as resolved.
	// Status stays "unknown" for the same reason — the key really is unknown.
	Suggestions []nearCiteKeyMatch `json:"suggestions,omitempty"`
}

type bibcheckFileReport struct {
	File    string              `json:"file"`
	Format  string              `json:"format"`
	Summary bibcheckSummary     `json:"summary"`
	Keys    []bibcheckKeyResult `json:"keys"`
}

type bibcheckReport struct {
	Manuscript string               `json:"manuscript,omitempty"`
	Format     string               `json:"format,omitempty"`
	Summary    bibcheckSummary      `json:"summary"`
	Keys       []bibcheckKeyResult  `json:"keys"`
	Files      []bibcheckFileReport `json:"files,omitempty"`
	Includes   []bibcheckInclude    `json:"includes,omitempty"`
	Findings   []Finding            `json:"findings"`
	// Retractions and Skipped appear only under --check-retractions.
	// Retractions says what the CrossRef lookup covered; a Skipped entry
	// means a lookup could not run, which is never an all-clear.
	Retractions *bibcheckRetractionSummary `json:"retractions,omitempty"`
	Skipped     []healthSkip               `json:"skipped,omitempty"`
}

// bibcheckInclude is one file traversed through \input{} or \include{}
// under --follow-includes, with the file and line that pulled it in.
type bibcheckInclude struct {
	File         string `json:"file"`
	IncludedFrom string `json:"included_from"`
	Line         int    `json:"line"`
}

// TeX include commands followed by --follow-includes: only the braced forms.
var latexIncludeRE = regexp.MustCompile(`\\(?:input|include)\s*\{([^}\n]*)\}`)

func newItemsBibcheckCmd(flags *rootFlags) *cobra.Command {
	var failOnUnknown bool
	var failOn string
	var followIncludes bool
	var checkRetractions bool

	cmd := &cobra.Command{
		Use:   "bibcheck <manuscript...>",
		Short: "Check manuscript citation keys against the synced Better BibTeX library",
		Example: `  zotio items bibcheck paper.tex
  zotio items bibcheck manuscript.md --fail-on-unknown
  zotio items bibcheck paper.tex chapter.md --json
  zotio items bibcheck chapter.qmd --fail-on high
  zotio items bibcheck paper.tex --check-retractions --fail-on high`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			gate := ""
			// A profile sets the value without marking the flag changed.
			if failOn != "" || cmd.Flags().Changed("fail-on") {
				parsed, err := parseFailOnSeverity("fail-on", failOn)
				if err != nil {
					return err
				}
				gate = parsed
			}

			occurrences := make([]bibcheckOccurrence, 0)
			formats := make(map[string]string, len(args))
			var tree *bibcheckIncludeWalker
			if followIncludes {
				walker, err := newBibcheckIncludeWalker(args)
				if err != nil {
					return err
				}
				tree = walker
			}
			for _, path := range args {
				if tree != nil && strings.ToLower(filepath.Ext(path)) == ".tex" {
					parsed, err := tree.walkRoot(path)
					if err != nil {
						return err
					}
					formats[path] = "tex"
					occurrences = append(occurrences, parsed...)
					continue
				}
				parsed, format, err := parseManuscriptCitationOccurrences(path)
				if err != nil {
					return err
				}
				formats[path] = format
				occurrences = append(occurrences, parsed...)
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if rawDB == nil {
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			if err := requireBibcheckCitekeyPlane(cmd, flags, formats, rawDB.DB()); err != nil {
				return err
			}
			db := localQueryStore{rawDB}

			items, err := loadCitekeyItemsContext(cmd.Context(), db)
			if err != nil {
				return err
			}
			incompleteRows, err := queryCitationIncompleteItems(cmd.Context(), db, 0, "")
			if err != nil {
				return fmt.Errorf("querying incomplete citation items: %w", err)
			}

			var source FindingSource
			source.Kind = "local"
			if _, lastSynced, _, err := db.GetSyncStateContext(cmd.Context(), "items"); err == nil && !lastSynced.IsZero() {
				syncedAt := lastSynced
				source.SyncedAt = &syncedAt
			}

			report := buildBibcheckReportFromOccurrences(args, formats, occurrences, items, incompleteRows, source)
			if tree != nil {
				report.Includes = tree.includes
				for i := range tree.findings {
					tree.findings[i].Source = source
				}
				report.Findings = append(report.Findings, tree.findings...)
			}
			if checkRetractions {
				cited := collectBibcheckCitedItems(occurrences, bibcheckCiteKeyResolver(items))
				retractions, err := runBibcheckRetractionCheck(cmd.Context(), flags, db, cited, source)
				if err != nil {
					return err
				}
				report.Findings = append(report.Findings, retractions.Findings...)
				report.Retractions = &retractions.Summary
				report.Skipped = retractions.Skipped
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			scopeFindingCommands(flags, report.Findings)
			if err := printBibcheckReport(cmd, flags, report); err != nil {
				return err
			}
			if tree != nil && len(tree.findings) > 0 {
				return gateErr(fmt.Errorf("bibcheck found %d include error(s)", len(tree.findings)))
			}
			if failOnUnknown && (report.Summary.Unknown > 0 || report.Summary.Ambiguous > 0) {
				return gateErr(fmt.Errorf("bibcheck found %d unknown and %d ambiguous citation key(s)", report.Summary.Unknown, report.Summary.Ambiguous))
			}
			if bibcheckGateTriggered(gate, report.Findings) {
				return gateErr(fmt.Errorf("bibcheck found %d finding(s) at or above %s", bibcheckGateCount(gate, report.Findings), gate))
			}
			// A retraction lookup that could not run leaves the gate unable to
			// certify the manuscript: exit 9, like library health, not a pass.
			if len(report.Skipped) > 0 && failOnRank(gate) > 0 {
				return preconditionErr(fmt.Errorf("bibcheck could not certify cited works against CrossRef: %s", report.Skipped[0].Detail))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&failOnUnknown, "fail-on-unknown", false, "Exit 11 when any cited key is unknown or ambiguous")
	cmd.Flags().StringVar(&failOn, "fail-on", "", "Exit 11 when findings reach this severity: critical, high, info, any, or none")
	cmd.Flags().BoolVar(&followIncludes, "follow-includes", false, "Also check .tex files pulled in by \\input{PATH} and \\include{PATH}, resolved from the named file's directory; a missing include or a cycle exits 11. Only the braced forms are followed: not \\input PATH, \\subfile, or \\import")
	cmd.Flags().BoolVar(&checkRetractions, "check-retractions", false, "Also look up the DOI of every cited library item at CrossRef (network) and report retracted works (critical) and expressions of concern (high) at the manuscript line that cites them. Off by default; a lookup that fails is reported as skipped and, under --fail-on, exits 9 instead of passing")

	return cmd
}

// requireBibcheckCitekeyPlane enforces better_bibtex for the manuscripts that
// cite by Better BibTeX citation key (.tex, .md, .markdown, .qmd). Word and
// LibreOffice manuscripts name items by Zotero item key, so a library without
// citation keys still resolves them and this gate does not apply. Central
// preflight cannot make that call: it sees the registry entry, not the file
// extensions, so the requirement is enforced here once the formats are known.
func requireBibcheckCitekeyPlane(cmd *cobra.Command, flags *rootFlags, formats map[string]string, db *store.GuardedDB) error {
	needsCitekeys := false
	for _, format := range formats {
		if format != zoteroFieldsFormat {
			needsCitekeys = true
			break
		}
	}
	if !needsCitekeys {
		return nil
	}
	ok, detail, err := betterBibTeXCitationKeys(cmd.Context(), db)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, commandRegistryPath(cmd), preconditionBetterBibTeX, detail,
		remediationFor(cmd.Context(), flags, preconditionBetterBibTeX))
}

// Dispatch manuscript parsing by supported extension only.
func parseManuscriptCitationOccurrences(path string) ([]bibcheckOccurrence, string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	var format string
	switch ext {
	case ".tex":
		format = "tex"
	case ".md", ".markdown", ".qmd":
		format = "pandoc-markdown"
	case ".docx", ".odt":
		occurrences, err := parseZoteroFieldOccurrences(path, ext)
		return occurrences, zoteroFieldsFormat, err
	default:
		if ext == "" {
			ext = "<none>"
		}
		return nil, "", usageErr(fmt.Errorf("unsupported manuscript extension %q; supported formats: .tex, .md, .markdown, .qmd, .docx, .odt", ext))
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", inputFileErr(fmt.Errorf("reading manuscript %q: %w", path, err))
	}
	content := string(data)
	if format == "tex" {
		return parseLatexCitationOccurrences(path, content), format, nil
	}
	return parsePandocMarkdownCitationOccurrences(path, content), format, nil
}

// parseLatexCitationOccurrences finds citation commands in TeX source outside
// comments and literal environments, so a commented-out or verbatim \cite is
// not read as a citation.
func parseLatexCitationOccurrences(path, content string) []bibcheckOccurrence {
	return latexCitationOccurrences(path, latexIncludeSearchText(content), content)
}

// latexCitationOccurrences finds citation commands in text that
// latexIncludeSearchText has already masked from source. Masking preserves
// byte offsets, so every occurrence keeps the line it has in the source. An
// occurrence reports the line of its command.
func latexCitationOccurrences(path, text, source string) []bibcheckOccurrence {
	lines := lineStartOffsets(text)
	var closers map[int]int
	out := make([]bibcheckOccurrence, 0)
	for i := 0; i < len(text); {
		k := strings.IndexByte(text[i:], '\\')
		if k < 0 {
			break
		}
		i += k
		name := texControlWord(text, i)
		if name == "" {
			i += 2 // a control symbol, so \\cite is a line break and a word
			continue
		}
		start := i
		i += 1 + len(name)
		shape, ok := latexCiteCommands[name]
		if name == "begin" {
			i = skipTexSpace(text, i)
			if rest, found := strings.CutPrefix(text[i:], "{"); found {
				if env, _, closed := strings.Cut(rest, "}"); closed {
					if shape, ok = latexCiteEnvironments[env]; ok {
						i += len(env) + 2
					}
				}
			}
		}
		if !ok {
			continue
		}
		if closers == nil {
			closers = texGroupClosers(text)
		}
		line := lineNumberForOffset(lines, start)
		for _, list := range latexCiteKeyGroups(text, source, i, shape, closers) {
			for _, key := range appendCiteKeyList(nil, list) {
				out = append(out, bibcheckOccurrence{CiteKey: key, File: path, Line: line, Format: "tex"})
			}
		}
	}
	return out
}

// latexCiteKeyGroups reads the arguments of the citation command whose name
// ends at pos and returns the contents of its key groups.
func latexCiteKeyGroups(text, source string, pos int, shape latexCiteShape, closers map[int]int) []string {
	// group consumes the next argument if it opens with open.
	group := func(open byte) (string, bool) {
		p := skipTexSpace(text, pos)
		if p >= len(text) || text[p] != open {
			return "", false
		}
		end, ok := closers[p]
		if !ok {
			return "", false
		}
		pos = end + 1
		return text[p+1 : end], true
	}
	pos = skipTexSpace(text, pos)
	if pos < len(text) && text[pos] == '*' {
		pos = skipTexSpace(text, pos+1)
	}
	// A beamer overlay or an apacite prefix: \cite<2->{key}.
	if pos < len(text) && text[pos] == '<' {
		if end := strings.IndexByte(text[pos:lineEnd(text, pos)], '>'); end >= 0 {
			pos += end + 1
		}
	}
	if shape.language {
		group('{')
	}
	if shape.multi { // (multiprenote)(multipostnote)
		if _, ok := group('('); ok {
			group('(')
		}
	}
	var out []string
	for {
		if _, ok := group('['); ok {
			group('[')
		}
		if shape.volume {
			if _, ok := group('{'); !ok {
				return out
			}
			group('[')
		}
		keys, ok := group('{')
		if !ok {
			return out
		}
		if shape.format {
			group('[')
			if p := skipTexSpace(text, pos); p >= len(text) || text[p] != '{' {
				return out
			}
		}
		out = append(out, keys)
		// A multicite reads on while another group follows; a blank line ends
		// the paragraph, and with it the command. The source tells a blank
		// line from a masked comment line.
		if !shape.multi || hasBlankLine(source[pos:skipTexSpace(text, pos)]) {
			return out
		}
	}
}

// texGroupClosers maps the offset of every {, [ and ( to the offset that
// closes it, in one pass. A ] or ) closes every pending opener of its kind at
// the same brace depth, as TeX ends a delimited argument at the first one.
func texGroupClosers(text string) map[int]int {
	type frame struct {
		brace            int
		brackets, parens []int
	}
	closers := make(map[int]int)
	stack := []frame{{}}
	for i := 0; i < len(text); i++ {
		top := &stack[len(stack)-1]
		switch text[i] {
		case '\\':
			i++
		case '{':
			stack = append(stack, frame{brace: i})
		case '}':
			if len(stack) > 1 {
				closers[top.brace] = i
				stack = stack[:len(stack)-1]
			}
		case '[':
			top.brackets = append(top.brackets, i)
		case '(':
			top.parens = append(top.parens, i)
		case ']':
			for _, open := range top.brackets {
				closers[open] = i
			}
			top.brackets = top.brackets[:0]
		case ')':
			for _, open := range top.parens {
				closers[open] = i
			}
			top.parens = top.parens[:0]
		}
	}
	return closers
}

// texControlWord returns the letters of the control word whose backslash is
// at i, or "" for a control symbol.
func texControlWord(s string, i int) string {
	end := i + 1
	for end < len(s) && isASCIILetter(s[end]) {
		end++
	}
	return s[i+1 : end]
}

func skipTexSpace(s string, i int) int {
	for i < len(s) && strings.IndexByte(" \t\r\n", s[i]) >= 0 {
		i++
	}
	return i
}

// hasBlankLine reports whether a run of source holds an empty line.
func hasBlankLine(s string) bool {
	lines := strings.Split(s, "\n")
	for i := 1; i < len(lines)-1; i++ {
		if strings.TrimSpace(lines[i]) == "" {
			return true
		}
	}
	return false
}

// bibcheckIncludeWalker follows \input{}/\include{} across every named root.
// TeX resolves an include against the compile directory, so the same file can
// pull in different chapters under roots in different directories: each root
// directory gets its own traversal, keyed by cleaned absolute path, and roots
// that share a directory share it. A file reached from more than one
// traversal contributes its citations once.
type bibcheckIncludeWalker struct {
	// visited maps a root's absolute directory to the files already read
	// in that directory's traversal.
	visited map[string]map[string]bool
	// named maps the absolute path of each .tex file named on the command
	// line to the path as given, so a named file reached through an include
	// still reports under its own per-file entry.
	named map[string]string
	// cited holds the absolute paths whose citations are already counted.
	cited       map[string]bool
	seenInclude map[bibcheckInclude]bool
	seenFinding map[bibcheckSeenFinding]bool
	includes    []bibcheckInclude
	findings    []Finding
	// sourceOrder interleaves citations with includes for bibliography selection.
	// Bibcheck retains its root-first report order.
	sourceOrder bool
}

type bibcheckSeenFinding struct {
	kind, file, target string
	line               int
}

func newBibcheckIncludeWalker(paths []string) (*bibcheckIncludeWalker, error) {
	w := &bibcheckIncludeWalker{
		visited:     make(map[string]map[string]bool),
		named:       make(map[string]string),
		cited:       make(map[string]bool),
		seenInclude: make(map[bibcheckInclude]bool),
		seenFinding: make(map[bibcheckSeenFinding]bool),
	}
	for _, path := range paths {
		if strings.ToLower(filepath.Ext(path)) != ".tex" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolving manuscript %q: %w", path, err)
		}
		if _, ok := w.named[abs]; !ok {
			w.named[abs] = path
		}
	}
	return w, nil
}

func (w *bibcheckIncludeWalker) walkRoot(root string) ([]bibcheckOccurrence, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolving manuscript %q: %w", root, err)
	}
	// TeX resolves \input paths against the compile directory, which is the
	// root file's directory, not the directory of the including file.
	rootDir := filepath.Dir(root)
	rootAbsDir := filepath.Dir(abs)
	visited := w.visited[rootAbsDir]
	if visited == nil {
		visited = make(map[string]bool)
		w.visited[rootAbsDir] = visited
	}
	if visited[abs] {
		return nil, nil
	}
	data, err := os.ReadFile(root)
	if err != nil {
		return nil, inputFileErr(fmt.Errorf("reading manuscript %q: %w", root, err))
	}
	visited[abs] = true
	label := w.label(abs, root)
	stack := map[string]string{abs: label}
	return w.walk(label, abs, string(data), rootDir, rootAbsDir, visited, stack), nil
}

// label is the path a file reports under: the path as given on the command
// line for a named file, else its path relative to the root.
func (w *bibcheckIncludeWalker) label(abs, display string) string {
	if name, ok := w.named[abs]; ok {
		return name
	}
	return display
}

func (w *bibcheckIncludeWalker) walk(path, pathAbs, content, rootDir, rootAbsDir string, visited map[string]bool, stack map[string]string) []bibcheckOccurrence {
	var out []bibcheckOccurrence
	cite := !w.cited[pathAbs]
	w.cited[pathAbs] = true
	// Citations and includes are both read from the masked text, so a
	// commented-out or verbatim \cite or \input is neither followed nor
	// counted. Masking once, then slicing, keeps a literal environment that
	// spans a segment boundary masked in every segment.
	text := latexIncludeSearchText(content)
	citationStart, citationLine := 0, 0
	appendCitations := func(end int) {
		if cite && w.sourceOrder {
			occurrences := latexCitationOccurrences(path, text[citationStart:end], content[citationStart:end])
			for i := range occurrences {
				occurrences[i].Line += citationLine
			}
			out = append(out, occurrences...)
			citationLine += strings.Count(text[citationStart:end], "\n")
			citationStart = end
		}
	}
	if cite && !w.sourceOrder {
		out = latexCitationOccurrences(path, text, content)
	}
	for _, inc := range latexIncludeTargets(text) {
		appendCitations(inc.offset)
		target := strings.TrimSpace(inc.path)
		if filepath.Ext(target) == "" {
			target += ".tex"
		}
		abs := filepath.Clean(target)
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(rootAbsDir, target)
		}
		display := abs
		if rel, err := filepath.Rel(rootAbsDir, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			display = filepath.Join(rootDir, rel)
		}
		display = w.label(abs, display)
		if from, onStack := stack[abs]; onStack {
			w.addFinding("include_cycle", fmt.Sprintf("Include cycle %s -> %s", path, from), path, inc.line, from)
			continue
		}
		if visited[abs] {
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			w.addFinding("include_missing", fmt.Sprintf("Missing include %s", display), path, inc.line, display)
			continue
		}
		visited[abs] = true
		if include := (bibcheckInclude{File: display, IncludedFrom: path, Line: inc.line}); !w.seenInclude[include] {
			w.seenInclude[include] = true
			w.includes = append(w.includes, include)
		}
		stack[abs] = display
		out = append(out, w.walk(display, abs, string(data), rootDir, rootAbsDir, visited, stack)...)
		delete(stack, abs)
	}
	appendCitations(len(content))
	return out
}

// addFinding records an include error once, however many root traversals
// reach the same file and line.
func (w *bibcheckIncludeWalker) addFinding(kind, title, file string, line int, target string) {
	key := bibcheckSeenFinding{kind: kind, file: file, target: target, line: line}
	if w.seenFinding[key] {
		return
	}
	w.seenFinding[key] = true
	w.findings = append(w.findings, bibcheckIncludeFinding(kind, title, file, line, target))
}

func bibcheckIncludeFinding(kind, title, file string, line int, target string) Finding {
	return Finding{
		Kind:     kind,
		Severity: sevHigh,
		Title:    title,
		Evidence: map[string]any{
			"file":      file,
			"line":      line,
			"file_line": bibcheckLocationString(bibcheckLocation{File: file, Line: line}),
			"include":   target,
		},
		RecommendedAction: &RecommendedAction{Text: "Fix the \\input/\\include path in the manuscript"},
	}
}

type latexInclude struct {
	path   string
	line   int
	offset int
}

// Environments whose body TeX reads as literal text: an \input inside one is
// an example, not an include.
var latexLiteralBeginRE = regexp.MustCompile(`\\begin\s*\{(verbatim\*?|Verbatim\*?|lstlisting|minted|comment)\}`)

// latexIncludeTargets finds braced \input/\include commands in text, which is
// latexIncludeSearchText output: comments and literal environments are
// already masked. It matches over the whole cleaned text, so a command split
// from its braced argument by a newline or a comment is still found, at the
// line of the command.
func latexIncludeTargets(text string) []latexInclude {
	lines := lineStartOffsets(text)
	var out []latexInclude
	for _, m := range latexIncludeRE.FindAllStringSubmatchIndex(text, -1) {
		out = append(out, latexInclude{path: text[m[2]:m[3]], line: lineNumberForOffset(lines, m[0]), offset: m[0]})
	}
	return out
}

// latexIncludeSearchText masks comments and literal environment bodies from
// content, preserving byte offsets and line numbers.
func latexIncludeSearchText(content string) string {
	var b strings.Builder
	b.Grow(len(content))
	literalEnd := ""
	mask := func(n int) {
		for range n {
			b.WriteByte(' ')
		}
	}
	for i, line := range strings.Split(content, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		for line != "" {
			if literalEnd != "" {
				end := strings.Index(line, literalEnd)
				if end < 0 {
					mask(len(line))
					break
				}
				mask(end + len(literalEnd))
				line = line[end+len(literalEnd):]
				literalEnd = ""
				continue
			}
			code := texLineCode(line)
			loc := latexLiteralBeginRE.FindStringSubmatchIndex(code)
			if loc == nil {
				b.WriteString(code)
				mask(len(line) - len(code))
				break
			}
			b.WriteString(code[:loc[0]])
			literalEnd = `\end{` + code[loc[2]:loc[3]] + `}`
			mask(loc[1] - loc[0])
			// code is a prefix of line, so the offsets carry over; a % after
			// the \begin is literal text, not a comment.
			line = line[loc[1]:]
		}
	}
	return b.String()
}

// texLineCode returns the part of line that TeX reads as source: it ends at
// the comment, and literal arguments (\url, \verb and the like), where % and
// \cite are plain characters, are blanked. Offsets match line.
func texLineCode(line string) string {
	var masked []byte
	end := len(line)
	for i := 0; i < len(line); {
		if line[i] == '%' {
			end = i
			break
		}
		if line[i] != '\\' {
			i++
			continue
		}
		name := texControlWord(line, i)
		if name == "" {
			// The second slash of a line break cannot begin an \input or
			// \begin. Hide it from both regexes but keep a control symbol
			// here so that the citation scanner still consumes two bytes.
			if i+1 < len(line) && line[i+1] == '\\' {
				if masked == nil {
					masked = []byte(line)
				}
				masked[i+1] = ' '
			}
			i += 2
			continue
		}
		i += 1 + len(name)
		from, to := texLiteralArg(line, name, i)
		if to <= from {
			continue
		}
		if masked == nil {
			masked = []byte(line)
		}
		for j := from; j < to; j++ {
			masked[j] = ' '
		}
		i = to + 1 // past the closing brace or delimiter
	}
	if masked != nil {
		return string(masked[:end])
	}
	return line[:end]
}

// texLiteralArg returns the bounds of the literal argument of the command
// name, whose name ends at p, or an empty range.
func texLiteralArg(line, name string, p int) (int, int) {
	// \path is also a TikZ command, so only the usual delimiters count.
	delimiters := `|!+="`
	skipOption := func() {
		if p = skipTexSpace(line, p); p < len(line) && line[p] == '[' {
			if end := strings.IndexByte(line[p:], ']'); end >= 0 {
				p += end + 1
			}
		}
		p = skipTexSpace(line, p)
	}
	switch name {
	case "url", "nolinkurl", "path":
		p = skipTexSpace(line, p)
	case "href":
		skipOption()
		delimiters = ""
	case "lstinline":
		skipOption()
	case "mintinline":
		skipOption()
		if end := strings.IndexByte(line[p:], '}'); end >= 0 {
			p = skipTexSpace(line, p+end+1)
		}
	case "verb":
		if p < len(line) && line[p] == '*' {
			p++
		}
		p = skipTexSpace(line, p)
		if p < len(line) && !isASCIILetter(line[p]) {
			delimiters = line[p : p+1]
		}
	default:
		return 0, 0
	}
	if p >= len(line) {
		return 0, 0
	}
	if name != "verb" && line[p] == '{' {
		depth := 0
		for i := p; i < len(line); i++ {
			switch line[i] {
			case '\\':
				i++
			case '{':
				depth++
			case '}':
				if depth--; depth == 0 {
					return p + 1, i
				}
			}
		}
		return 0, 0
	}
	if strings.IndexByte(delimiters, line[p]) >= 0 {
		if end := strings.IndexByte(line[p+1:], line[p]); end >= 0 {
			return p + 1, p + 1 + end
		}
	}
	return 0, 0
}

// parsePandocMarkdownCitationOccurrences finds Pandoc citations in one pass,
// outside code blocks, code spans, HTML comments, link destinations and URLs.
// YAML metadata is read too: Pandoc reads its values as Markdown, nocite among
// them.
func parsePandocMarkdownCitationOccurrences(path, content string) []bibcheckOccurrence {
	out := make([]bibcheckOccurrence, 0)
	line, lineStart := 1, true
	// Each records how far a search for a closer already failed, so that
	// unclosed openers cannot make the pass quadratic.
	noFence := map[markdownFenceKind]markdownFenceMiss{}
	noTicks := map[int]int{}
	noParen, noBrace, noCommentEnd := 0, 0, false
	// skip moves past a masked region, keeping the line count.
	i := 0
	skip := func(end int) {
		line += strings.Count(content[i:end], "\n")
		i = end
	}
	for i < len(content) {
		if lineStart {
			lineStart = false
			if end := markdownFencedBlockEnd(content, i, noFence); end >= 0 {
				skip(end)
				continue
			}
		}
		switch content[i] {
		case '\n':
			line++
			lineStart = true
			i++
		case '\\':
			i++
			if i < len(content) && content[i] != '\n' {
				i++
			}
		case '`':
			n := countSameByte(content, i, '`')
			if i < noTicks[n] {
				i += n
				continue
			}
			end, stopped := findClosingBackticks(content, i+n, n)
			if end < 0 {
				noTicks[n] = stopped
				i += n
				continue
			}
			skip(end + n)
		case '<':
			if !noCommentEnd && strings.HasPrefix(content[i:], "<!--") {
				if end := strings.Index(content[i+4:], "-->"); end >= 0 {
					skip(i + 4 + end + 3)
					continue
				}
				noCommentEnd = true
			}
			i++
		case ']': // ](destination "title")
			i++
			if i < noParen || i >= len(content) || content[i] != '(' || closesFootnoteRef(content, i-1) {
				continue
			}
			if end := closingOnLine(content, i, '(', ')'); end >= 0 {
				i = end + 1
			} else {
				noParen = lineEnd(content, i)
			}
		case ':':
			if i > 0 && isASCIILetter(content[i-1]) && strings.HasPrefix(content[i:], "://") {
				i = skipMarkdownURL(content, i+3)
				continue
			}
			i++
		case '@':
			// An email address. Underscores alone are emphasis: _@key said_.
			prev, _ := utf8.DecodeLastRuneInString(strings.TrimRight(content[:i], "_"))
			i++
			if isCiteKeyRune(prev) {
				continue
			}
			var key string
			if i < len(content) && content[i] == '{' {
				if i < noBrace {
					continue
				}
				end := closingOnLine(content, i, '{', '}')
				if end < 0 {
					noBrace = lineEnd(content, i)
					continue
				}
				key, i = content[i+1:end], end+1
			} else {
				end := pandocCiteKeyEnd(content, i)
				key, i = content[i:end], end
			}
			if key != "" && key != "*" {
				out = append(out, bibcheckOccurrence{CiteKey: key, File: path, Line: line, Format: "pandoc-markdown"})
			}
		default:
			i++
		}
	}
	return out
}

type markdownFenceKind struct {
	ch     byte
	quoted bool
}

// markdownFenceMiss records that no fence of at least n closes before until.
type markdownFenceMiss struct{ n, until int }

// markdownFencedBlockEnd returns the end of the closing line of the code fence
// opened by the line at start, or -1. As in Pandoc, an opener that nothing
// closes is ordinary text. A fence in a block quote closes within the quote.
func markdownFencedBlockEnd(content string, start int, misses map[markdownFenceKind]markdownFenceMiss) int {
	end := lineEnd(content, start)
	opener := strings.TrimSpace(content[start:end])
	prefix := markdownContainerRE.FindString(opener)
	ch, n, ok := bibcheckMarkdownFence(opener[len(prefix):])
	if !ok {
		return -1
	}
	kind := markdownFenceKind{ch: ch, quoted: strings.Contains(prefix, ">")}
	if miss, seen := misses[kind]; seen && start < miss.until && n >= miss.n {
		return -1
	}
	for end < len(content) {
		next := end + 1
		end = lineEnd(content, next)
		line := strings.TrimSpace(content[next:end])
		if kind.quoted {
			if line == "" {
				break
			}
			line = strings.TrimLeft(line, "> \t")
		}
		// Only the opener may have an info string. A code example can
		// itself contain a line such as ```python.
		if len(line) >= n && countSameByte(line, 0, ch) == len(line) {
			return end
		}
	}
	misses[kind] = markdownFenceMiss{n: n, until: end}
	return -1
}

// closesFootnoteRef reports whether the ] at i ends a [^label], after which a
// parenthesis is prose, not a link destination.
func closesFootnoteRef(s string, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch s[j] {
		case '[':
			return strings.HasPrefix(s[j+1:], "^")
		case ']', ' ', '\n':
			return false
		}
	}
	return false
}

// isCiteKeyRune reports whether r is a letter, digit or underscore. Combining
// marks count, so that decomposed diacritics do not cut a key.
func isCiteKeyRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

// pandocCiteKeyEnd applies Pandoc's unbraced citekey grammar from start: a
// letter, digit or _, then those and single internal punctuation marks.
func pandocCiteKeyEnd(s string, start int) int {
	end := start
	for end < len(s) {
		r, size := utf8.DecodeRuneInString(s[end:])
		if isCiteKeyRune(r) {
			end += size
			continue
		}
		if end == start || !strings.ContainsRune(":.#$%&-+?<>~/", r) {
			break
		}
		if next, _ := utf8.DecodeRuneInString(s[end+size:]); !isCiteKeyRune(next) {
			break
		}
		end += size
	}
	return end
}

func lineEnd(s string, i int) int {
	if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
		return i + n
	}
	return len(s)
}

// closingOnLine returns the offset that balances the opener at start before
// the line ends, or -1.
func closingOnLine(s string, start int, open, closer byte) int {
	depth := 0
	for i := start; i < len(s) && s[i] != '\n'; i++ {
		switch s[i] {
		case open:
			depth++
		case closer:
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// skipMarkdownURL returns the end of the bare or angle-bracketed URL that
// continues at i. An unbalanced ) or ] belongs to the surrounding text, and so
// does an @ that does not look like part of a path or query.
func skipMarkdownURL(s string, i int) int {
	parens, brackets := 0, 0
	for ; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n', '<', '>', '"', '`':
			return i
		case '@':
			if prev, _ := utf8.DecodeLastRuneInString(s[:i]); !isCiteKeyRune(prev) && !strings.ContainsRune("/=:", prev) {
				return i
			}
		case '(':
			parens++
		case '[':
			brackets++
		case ')':
			if parens--; parens < 0 {
				return i
			}
		case ']':
			if brackets--; brackets < 0 {
				return i
			}
		}
	}
	return i
}

func lineStartOffsets(content string) []int {
	starts := []int{0}
	for i, ch := range content {
		if ch == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func lineNumberForOffset(starts []int, offset int) int {
	line := sort.Search(len(starts), func(i int) bool { return starts[i] > offset })
	if line == 0 {
		return 1
	}
	return line
}

func appendCiteKeyList(keys []string, raw string) []string {
	for _, part := range strings.Split(raw, ",") {
		key := strings.TrimSpace(part)
		// A # is a macro parameter, as in \newcommand{\c}[1]{\cite{#1}}.
		if key == "" || key == "*" || strings.Contains(key, "#") {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

func bibcheckMarkdownFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	// A backtick fence cannot hold a backtick after it: ```x``` is a code span.
	if ch == '`' && strings.IndexByte(trimmed[n:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, n >= 3
}

func countSameByte(s string, start int, ch byte) int {
	n := 0
	for start+n < len(s) && s[start+n] == ch {
		n++
	}
	return n
}

// findClosingBackticks returns the offset of the run of exactly n backticks
// that closes a code span, or -1 and where the paragraph ended.
func findClosingBackticks(s string, start, n int) (int, int) {
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '`':
			m := countSameByte(s, i, '`')
			if m == n {
				return i, 0
			}
			i += m - 1
		case '\n':
			if markdownBlockStartRE.MatchString(s[i+1 : lineEnd(s, i+1)]) {
				return -1, i
			}
		}
	}
	return -1, len(s)
}

// withoutCrossReferences drops Markdown occurrences that name a figure, table
// or other label. A key the library holds exactly stays a citation.
func withoutCrossReferences(occurrences []bibcheckOccurrence, byCiteKey map[string][]citekeyItem) []bibcheckOccurrence {
	out := make([]bibcheckOccurrence, 0, len(occurrences))
	for _, o := range occurrences {
		if o.Format == "pandoc-markdown" && len(byCiteKey[o.CiteKey]) == 0 && markdownCrossRefRE.MatchString(o.CiteKey) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// Cross-reference manuscript keys against the shared Better BibTeX citekey inventory.
func buildBibcheckReportFromOccurrences(paths []string, formats map[string]string, occurrences []bibcheckOccurrence, items []citekeyItem, incompleteRows []map[string]any, source FindingSource) bibcheckReport {
	byCiteKey := bibcheckItemsByCiteKey(items)
	order, counts, locationsByCiteKey, occurrencesByFile := summarizeBibcheckOccurrences(withoutCrossReferences(occurrences, byCiteKey))
	keys, summary := buildBibcheckKeyResults(order, counts, byCiteKey)
	findings, incompleteByFile := buildBibcheckFindings(order, locationsByCiteKey, byCiteKey, incompleteRows, source)
	for _, finding := range findings {
		if finding.Kind == "incomplete_citation" {
			summary.Incomplete++
		}
	}

	report := bibcheckReport{
		Summary:  summary,
		Keys:     keys,
		Findings: findings,
	}
	if len(paths) == 1 {
		report.Manuscript = paths[0]
		report.Format = formats[paths[0]]
		return report
	}

	report.Files = make([]bibcheckFileReport, 0, len(paths))
	for _, path := range paths {
		fileOrder, fileCounts, _, _ := summarizeBibcheckOccurrences(occurrencesByFile[path])
		fileKeys, fileSummary := buildBibcheckKeyResults(fileOrder, fileCounts, byCiteKey)
		fileSummary.Incomplete = incompleteByFile[path]
		report.Files = append(report.Files, bibcheckFileReport{
			File:    path,
			Format:  formats[path],
			Summary: fileSummary,
			Keys:    fileKeys,
		})
	}
	return report
}

// "zotero:ABCD1234" is also a valid literal Better BibTeX key. Keep
// Word/LibreOffice fields in a separate index namespace; a NUL cannot
// occur in a Zotero key. Reports keep the original spelling.
const bibcheckFieldIndex = "\x00"

func (o bibcheckOccurrence) indexKey() string {
	if o.Format == zoteroFieldsFormat {
		return bibcheckFieldIndex + o.CiteKey
	}
	return o.CiteKey
}

func bibcheckItemsByCiteKey(items []citekeyItem) map[string][]citekeyItem {
	byCiteKey := make(map[string][]citekeyItem, 2*len(items))
	for _, item := range items {
		// Zotero Word/LibreOffice fields cite by item key, not citekey, so
		// every item is addressable that way even without a Better BibTeX key.
		byCiteKey[bibcheckFieldIndex+zoteroFieldKeyPrefix+item.Key] = []citekeyItem{item}
		if item.CiteKey == "" {
			continue
		}
		byCiteKey[item.CiteKey] = append(byCiteKey[item.CiteKey], item)
	}
	// Word and LibreOffice follow a merge: a field that cites a merged item
	// means the item that replaced it.
	merged := make(map[string][]citekeyItem)
	for _, item := range items {
		for _, old := range item.Replaces {
			key := bibcheckFieldIndex + zoteroFieldKeyPrefix + old
			if _, live := byCiteKey[key]; !live {
				merged[key] = append(merged[key], item)
			}
		}
	}
	maps.Copy(byCiteKey, merged)
	for citeKey := range byCiteKey {
		matches := byCiteKey[citeKey]
		sort.Slice(matches, func(i, j int) bool { return citekeyItemLess(matches[i], matches[j]) })
		byCiteKey[citeKey] = matches
	}
	return byCiteKey
}

func summarizeBibcheckOccurrences(occurrences []bibcheckOccurrence) ([]string, map[string]int, map[string][]bibcheckLocation, map[string][]bibcheckOccurrence) {
	order := make([]string, 0, len(occurrences))
	counts := make(map[string]int, len(occurrences))
	locationsByCiteKey := make(map[string][]bibcheckLocation, len(occurrences))
	occurrencesByFile := make(map[string][]bibcheckOccurrence)
	for _, occurrence := range occurrences {
		if occurrence.CiteKey == "" {
			continue
		}
		key := occurrence.indexKey()
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
		if occurrence.File != "" {
			locationsByCiteKey[key] = append(locationsByCiteKey[key], bibcheckLocation{File: occurrence.File, Line: occurrence.Line})
			occurrencesByFile[occurrence.File] = append(occurrencesByFile[occurrence.File], occurrence)
		}
	}
	return order, counts, locationsByCiteKey, occurrencesByFile
}

// buildBibcheckKeyResults resolves each cited key against the library
// inventory. A key that resolves to nothing is where this command is read
// most and used to answer least: bibcheck exists to catch a broken citation
// before a LaTeX build fails, and a key that is one character off is the
// commonest such break. So an unknown key also carries the closest keys in
// the library, ranked; the near-key data was already in the store.
func buildBibcheckKeyResults(order []string, counts map[string]int, byCiteKey map[string][]citekeyItem) ([]bibcheckKeyResult, bibcheckSummary) {
	keys := make([]bibcheckKeyResult, 0, len(order))
	var summary bibcheckSummary
	// Built at most once per call, and only when a key is actually unknown: a
	// manuscript whose citations all resolve must not pay for a walk over the
	// whole library, and this runs once per file as well as once overall.
	candidates := sync.OnceValue(func() []citeKeyCandidate {
		return bibcheckCiteKeyCandidates(byCiteKey)
	})
	for _, key := range order {
		matches := byCiteKey[key]
		result := bibcheckKeyResult{
			CiteKey:     strings.TrimPrefix(key, bibcheckFieldIndex),
			Occurrences: counts[key],
		}
		switch len(matches) {
		case 0:
			result.Status = "unknown"
			if !strings.HasPrefix(key, bibcheckFieldIndex) {
				result.Suggestions = rankNearCiteKeys(key, candidates(), nearCiteKeyMatchLimit)
			}
			summary.Unknown++
		case 1:
			result.Status = "ok"
			result.ItemKey = matches[0].Key
			result.Title = matches[0].Title
			summary.OK++
		default:
			result.Status = "ambiguous"
			result.Matches = make([]bibcheckMatch, 0, len(matches))
			for _, match := range matches {
				result.Matches = append(result.Matches, bibcheckMatch{ItemKey: match.Key, Title: match.Title})
			}
			summary.Ambiguous++
		}
		keys = append(keys, result)
	}
	summary.Total = len(keys)
	return keys, summary
}

// manuscriptCitationResolution is the outcome of resolving manuscript
// citation occurrences to library items: the unambiguous item keys in
// first-citation order, and every cited key that resolved to zero or several
// items, with the file and line of its first citation.
type manuscriptCitationResolution struct {
	ItemKeys   []string
	Unresolved []manuscriptUnresolvedCitation
}

type manuscriptUnresolvedCitation struct {
	Key      bibcheckKeyResult
	Location bibcheckLocation
}

// resolveManuscriptCitations resolves occurrences with the same unambiguous
// citekey rules bibcheck reports: a key held by exactly one item resolves; a
// key held by none is unknown; a key held by several is ambiguous.
func resolveManuscriptCitations(occurrences []bibcheckOccurrence, items []citekeyItem) manuscriptCitationResolution {
	byCiteKey := bibcheckItemsByCiteKey(items)
	order, counts, locationsByCiteKey, _ := summarizeBibcheckOccurrences(withoutCrossReferences(occurrences, byCiteKey))
	keys, _ := buildBibcheckKeyResults(order, counts, byCiteKey)
	var out manuscriptCitationResolution
	seen := make(map[string]bool, len(keys))
	for i, key := range keys {
		if key.Status != "ok" {
			var loc bibcheckLocation
			if locations := locationsByCiteKey[order[i]]; len(locations) > 0 {
				loc = locations[0]
			}
			out.Unresolved = append(out.Unresolved, manuscriptUnresolvedCitation{Key: key, Location: loc})
			continue
		}
		if !seen[key.ItemKey] {
			seen[key.ItemKey] = true
			out.ItemKeys = append(out.ItemKeys, key.ItemKey)
		}
	}
	return out
}

// parseManuscriptFiles parses each manuscript in order with the bibcheck
// parser, concatenating occurrences so first-citation order spans files.
// With followIncludes, .tex files are walked through the bibcheck include
// traversal, and its missing-include and cycle findings are returned.
func parseManuscriptFiles(paths []string, followIncludes bool) ([]bibcheckOccurrence, []Finding, error) {
	var tree *bibcheckIncludeWalker
	if followIncludes {
		walker, err := newBibcheckIncludeWalker(paths)
		if err != nil {
			return nil, nil, err
		}
		tree = walker
		tree.sourceOrder = true
	}
	var occurrences []bibcheckOccurrence
	for _, path := range paths {
		if tree != nil && strings.ToLower(filepath.Ext(path)) == ".tex" {
			parsed, err := tree.walkRoot(path)
			if err != nil {
				return nil, nil, err
			}
			occurrences = append(occurrences, parsed...)
			continue
		}
		parsed, _, err := parseManuscriptCitationOccurrences(path)
		if err != nil {
			return nil, nil, err
		}
		occurrences = append(occurrences, parsed...)
	}
	if tree == nil {
		return occurrences, nil, nil
	}
	return occurrences, tree.findings, nil
}

// bibcheckCiteKeyCandidates flattens the citekey inventory to one candidate
// per key. Where a key is held by several items the first is used, which is
// deterministic because bibcheckItemsByCiteKey has already sorted them: a
// suggestion names the key to type, and an ambiguous key is a separate
// problem this command already reports on its own row.
func bibcheckCiteKeyCandidates(byCiteKey map[string][]citekeyItem) []citeKeyCandidate {
	candidates := make([]citeKeyCandidate, 0, len(byCiteKey))
	for citeKey, items := range byCiteKey {
		if strings.HasPrefix(citeKey, bibcheckFieldIndex) {
			continue
		}
		if len(items) == 0 {
			continue
		}
		candidates = append(candidates, citeKeyCandidate{
			CiteKey: citeKey,
			ItemKey: items[0].Key,
			Title:   items[0].Title,
		})
	}
	return candidates
}

func buildBibcheckFindings(order []string, locationsByCiteKey map[string][]bibcheckLocation, byCiteKey map[string][]citekeyItem, incompleteRows []map[string]any, source FindingSource) ([]Finding, map[string]int) {
	incompleteByItem := make(map[string]map[string]any, len(incompleteRows))
	for _, row := range incompleteRows {
		key := sqlStringValue(row["key"])
		if key != "" {
			incompleteByItem[key] = row
		}
	}

	undefinedAction := &RecommendedAction{Text: "Add or correct the Better BibTeX key in Zotero, or fix the manuscript citation key"}
	incompleteAction := &RecommendedAction{Command: "zotio items enrich --missing-citation --keys-from -"}
	findings := make([]Finding, 0)
	incompleteByFile := make(map[string]int)
	for _, key := range order {
		matches := byCiteKey[key]
		locations := locationsByCiteKey[key]
		citeKey := strings.TrimPrefix(key, bibcheckFieldIndex)
		if len(matches) == 0 {
			findings = append(findings, Finding{
				Kind:              "undefined_citekey",
				Severity:          sevHigh,
				Title:             bibcheckUndefinedTitle(key),
				Evidence:          bibcheckEvidence(citeKey, locations, nil, ""),
				Source:            source,
				Autofixable:       false,
				RecommendedAction: bibcheckUndefinedAction(key, undefinedAction),
			})
			continue
		}

		for _, item := range matches {
			row, incomplete := incompleteByItem[item.Key]
			if !incomplete {
				continue
			}
			for _, file := range bibcheckLocationFiles(locations) {
				incompleteByFile[file]++
			}
			findings = append(findings, Finding{
				Kind:              "incomplete_citation",
				Severity:          sevHigh,
				ItemKey:           item.Key,
				Title:             item.Title,
				Evidence:          bibcheckEvidence(citeKey, locations, bibcheckMissingFields(sqlStringValue(row["missing"])), sqlStringValue(row["item_type"])),
				Source:            source,
				Autofixable:       true,
				RecommendedAction: incompleteAction,
			})
		}
	}
	return findings, incompleteByFile
}

func bibcheckEvidence(citeKey string, locations []bibcheckLocation, missingFields []string, itemType string) map[string]any {
	evidence := map[string]any{
		"citekey":    citeKey,
		"locations":  locations,
		"file_lines": bibcheckFileLines(locations),
	}
	if len(locations) > 0 {
		evidence["file"] = locations[0].File
		evidence["line"] = locations[0].Line
		evidence["file_line"] = bibcheckLocationString(locations[0])
	}
	if len(missingFields) > 0 {
		evidence["missing"] = strings.Join(missingFields, ", ")
		evidence["missing_fields"] = missingFields
	}
	if itemType != "" {
		evidence["item_type"] = itemType
	}
	return evidence
}

func bibcheckMissingFields(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	fields := make([]string, 0, len(parts))
	for _, part := range parts {
		field := strings.TrimSpace(part)
		if field != "" {
			fields = append(fields, field)
		}
	}
	return fields
}

func bibcheckLocationFiles(locations []bibcheckLocation) []string {
	seen := make(map[string]bool, len(locations))
	files := make([]string, 0)
	for _, loc := range locations {
		if loc.File == "" || seen[loc.File] {
			continue
		}
		seen[loc.File] = true
		files = append(files, loc.File)
	}
	return files
}

func bibcheckFileLines(locations []bibcheckLocation) []string {
	lines := make([]string, 0, len(locations))
	for _, loc := range locations {
		lines = append(lines, bibcheckLocationString(loc))
	}
	return lines
}

func bibcheckLocationString(loc bibcheckLocation) string {
	if loc.Line <= 0 {
		return loc.File
	}
	return loc.File + ":" + strconv.Itoa(loc.Line)
}

func bibcheckGateTriggered(failOn string, findings []Finding) bool {
	return bibcheckGateCount(failOn, findings) > 0
}

// bibcheckGateCount counts the findings at or above the --fail-on threshold.
func bibcheckGateCount(failOn string, findings []Finding) int {
	threshold := failOnRank(failOn)
	if threshold == 0 {
		return 0
	}
	n := 0
	for _, finding := range findings {
		if severityRank(finding.Severity) >= threshold {
			n++
		}
	}
	return n
}

func printBibcheckReport(cmd *cobra.Command, flags *rootFlags, report bibcheckReport) error {
	if flags.asJSON {
		return printCommandJSON(cmd.OutOrStdout(), report, flags)
	}
	if flags.quiet {
		return nil
	}

	out := cmd.OutOrStdout()
	if len(report.Files) == 0 {
		fmt.Fprintf(out, "Manuscript: %s (%s)\n", sanitizeForTerminal(report.Manuscript), report.Format)
	} else {
		fmt.Fprintf(out, "Manuscripts: %d files\n", len(report.Files))
	}
	fmt.Fprintf(out, "Summary: %d ok, %d unknown, %d ambiguous, %d incomplete (%d cited keys)\n\n", report.Summary.OK, report.Summary.Unknown, report.Summary.Ambiguous, report.Summary.Incomplete, report.Summary.Total)
	for _, file := range report.Files {
		fmt.Fprintf(out, "  %s (%s): %d ok, %d unknown, %d ambiguous, %d incomplete (%d cited keys)\n", sanitizeForTerminal(file.File), file.Format, file.Summary.OK, file.Summary.Unknown, file.Summary.Ambiguous, file.Summary.Incomplete, file.Summary.Total)
	}
	if len(report.Files) > 0 {
		fmt.Fprintln(out)
	}
	// An include finding can stand without any cited key, so "no keys" is
	// not the end of the report.
	if len(report.Keys) == 0 {
		fmt.Fprintln(out, "No citation keys found.")
	} else {
		rows := make([][]string, 0, len(report.Keys))
		for _, key := range report.Keys {
			itemKey := key.ItemKey
			title := key.Title
			if key.Status == "ambiguous" {
				itemKey, title = summarizeBibcheckMatches(key.Matches)
			}
			rows = append(rows, []string{key.CiteKey, key.Status, itemKey, title})
		}
		if err := flags.printTable(cmd, []string{"CITEKEY", "STATUS", "ITEM", "TITLE"}, rows); err != nil {
			return err
		}
		if err := printBibcheckKeySuggestions(out, report.Keys); err != nil {
			return err
		}
	}
	printBibcheckRetractionStatus(out, report)
	if len(report.Findings) == 0 {
		return nil
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Findings:")
	for _, finding := range report.Findings {
		// Prose, not a table: sanitized so a manuscript cannot forge a
		// finding line or recolour the terminal, and never truncated,
		// because a shortened key or path is a wrong report. The TeX parser
		// takes everything between the braces, so a \cite{} argument
		// reaches here with whatever bytes the file holds; the path comes
		// from the filesystem. The key table above gets the same treatment
		// through flags.printTable (root.go).
		citeKey, _ := finding.Evidence["citekey"].(string)
		citeKey = sanitizeForTerminal(citeKey)
		locationText := sanitizeForTerminal(formatBibcheckLocations(finding.Evidence["locations"]))
		switch finding.Kind {
		case "undefined_citekey":
			fmt.Fprintf(out, "  undefined_citekey high %s — %s\n", citeKey, locationText)
		case "include_missing", "include_cycle":
			fileLine, _ := finding.Evidence["file_line"].(string)
			fmt.Fprintf(out, "  %s high %s — %s\n", finding.Kind, sanitizeForTerminal(finding.Title), sanitizeForTerminal(fileLine))
		case "incomplete_citation":
			missing, _ := finding.Evidence["missing"].(string)
			if missing != "" {
				fmt.Fprintf(out, "  incomplete_citation high %s (%s) missing %s — %s\n", citeKey, sanitizeForTerminal(finding.ItemKey), missing, locationText)
			} else {
				fmt.Fprintf(out, "  incomplete_citation high %s (%s) — %s\n", citeKey, sanitizeForTerminal(finding.ItemKey), locationText)
			}
		case bibcheckRetractedKind, bibcheckConcernKind:
			printBibcheckRetractionFinding(out, finding)
		}
	}
	return nil
}

// printBibcheckKeySuggestions renders the closest library keys for the keys
// that resolved to nothing. It is a block of its own rather than a cell on
// the unknown row, because the table's ITEM and TITLE columns mean "the
// library entry this citation resolves to": a guess printed there would
// report a broken citation as resolved. The heading says outright that these
// are not matches, and the row keeps the cited key beside the suggestion so
// the reader can see the one character that differs.
func printBibcheckKeySuggestions(out io.Writer, keys []bibcheckKeyResult) error {
	printed := 0
	tw := newTabWriter(out)
	for _, key := range keys {
		if key.Status != "unknown" {
			continue
		}
		for _, suggestion := range key.Suggestions {
			if printed == 0 {
				fmt.Fprint(out, "\nUnknown keys — closest keys in your library (NOT matches; confirm before editing):\n")
				fmt.Fprintln(tw, "CITED\tSUGGESTION\tITEM\tTITLE\tSCORE")
			}
			// Every cell here is text zotio did not write: the cited key came
			// out of the manuscript, the rest out of the library. advisoryCell
			// (items_find.go) is the same treatment flags.printTable gives the
			// key table above, plus the tab this tabwriter reads as a column
			// break.
			title := advisoryCell(suggestion.Title)
			if title == "" {
				title = nearMatchMissingField
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.2f\n", advisoryCell(key.CiteKey), advisoryCell(suggestion.CiteKey), advisoryCell(suggestion.ItemKey), title, suggestion.Score)
			printed++
		}
	}
	if printed == 0 {
		return nil
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprint(out, "Fix the citation in the manuscript, or pin that key in Zotero. To read one: zotio items get <ITEM>\n")
	return nil
}

func formatBibcheckLocations(raw any) string {
	locations, ok := raw.([]bibcheckLocation)
	if !ok || len(locations) == 0 {
		return "no manuscript location"
	}
	return strings.Join(bibcheckFileLines(locations), ", ")
}

func summarizeBibcheckMatches(matches []bibcheckMatch) (string, string) {
	itemKeys := make([]string, 0, len(matches))
	titles := make([]string, 0, len(matches))
	for _, match := range matches {
		itemKeys = append(itemKeys, match.ItemKey)
		if match.Title != "" {
			titles = append(titles, match.Title)
		}
	}
	return strings.Join(itemKeys, ","), strings.Join(titles, " | ")
}
