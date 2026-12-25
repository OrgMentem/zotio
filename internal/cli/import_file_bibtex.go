// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var bibTeXEntryStartPattern = regexp.MustCompile(`@([a-zA-Z]+)\s*[{(]`)
var bibTeXAccessDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// bibTeXLinkPattern finds a web address, as \url{...} or bare, in free text.
var bibTeXLinkPattern = regexp.MustCompile(`\{?\\url\s*\{\s*(https?://[^{}\s]+)\s*\}\}?|(https?://[^{}\s]*[^{}\s.,;])`)
var bibTeXAuthorSplitPattern = regexp.MustCompile(`(?i)^\s+and\s+`)

// bibTeXBlock is one @type{...} or @type(...) block.
type bibTeXBlock struct {
	entryType string
	body      string
	// offset is where body starts in the file, for line numbers.
	offset int
}

// isRecord reports whether the block is a bibliographic record: @string
// defines macros and @xdata only lends fields to other entries.
func (b bibTeXBlock) isRecord() bool {
	return b.entryType != "string" && b.entryType != "xdata"
}

// scanBibTeXBlocks walks the file at top level only. It steps over each
// block's closing delimiter, so an `@word{` written inside a field value is
// never a block, and it drops @comment and @preamble. It returns the blocks
// read before any malformed one together with that block's error.
func scanBibTeXBlocks(content string) ([]bibTeXBlock, error) {
	blocks := make([]bibTeXBlock, 0)
	for offset := 0; offset < len(content); {
		loc := bibTeXEntryStartPattern.FindStringSubmatchIndex(content[offset:])
		if loc == nil {
			break
		}
		entryType := strings.ToLower(content[offset+loc[2] : offset+loc[3]])
		open := offset + loc[1] - 1
		var end int
		var err error
		if content[open] == '(' {
			end, err = findClosingParen(content, open)
		} else {
			end, err = findMatchingBrace(content, open)
		}
		if err != nil {
			return blocks, fmt.Errorf("%w (@%s at line %d)", err, entryType, lineNumber(content, open))
		}
		offset = end + 1
		if entryType == "comment" || entryType == "preamble" {
			continue
		}
		blocks = append(blocks, bibTeXBlock{entryType: entryType, body: content[open+1 : end], offset: open + 1})
	}
	return blocks, nil
}

func lineNumber(content string, pos int) int {
	return 1 + strings.Count(content[:pos], "\n")
}

// findMatchingBrace returns the index of the brace that closes the one at
// open. Braces always nest; a double quote is not a delimiter here because
// BibTeX gives it meaning only at the top of a field value, and inside braces
// it is a literal (an inch mark, a quoted word).
func findMatchingBrace(s string, open int) (int, error) {
	if open < 0 || open >= len(s) || s[open] != '{' {
		return -1, fmt.Errorf("invalid BibTeX entry")
	}
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("unterminated BibTeX entry")
}

// findClosingParen returns the index of the ")" that closes a parenthesised
// block: the first one outside braces and quoted values.
func findClosingParen(s string, open int) (int, error) {
	depth := 0
	inQuote := false
	for i := open + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
		case '"':
			if depth == 0 {
				inQuote = !inQuote
			}
		case ')':
			if depth == 0 && !inQuote {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("unterminated BibTeX entry")
}

// bibTeXMonths are the month macros every BibTeX style predefines.
var bibTeXMonths = [...]string{"January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"}

const (
	// What macros, xdata and crossref may add to a file; a large file may add
	// more. "@string{b = a # a}" doubles with every line, so without a limit a
	// small file could fill the memory.
	bibTeXMinExpansion = 64 << 20
	bibTeXMaxParents   = 16
)

// bibTeXExpansion counts the bytes that macros and parents have added.
type bibTeXExpansion struct{ used, limit int }

func (e *bibTeXExpansion) add(n int) error {
	if e.used += n; e.used > e.limit {
		return fmt.Errorf("the BibTeX macros and cross-references expand to more than %d MB", e.limit>>20)
	}
	return nil
}

type bibTeXRecord struct {
	entryType string
	// fields hold raw values: the outer delimiters are gone and macros are
	// expanded, but the LaTeX inside is untouched.
	fields map[string]string
}

func parseBibTeXItems(content, collection string, warn io.Writer) ([]map[string]any, error) {
	blocks, err := scanBibTeXBlocks(content)
	if err != nil {
		return nil, err
	}
	macros := make(map[string]string, len(bibTeXMonths))
	for _, month := range bibTeXMonths {
		macros[strings.ToLower(month[:3])] = month
	}
	warnings := &importWarnings{}
	expansion := &bibTeXExpansion{limit: max(bibTeXMinExpansion, 16*len(content))}
	records := make([]*bibTeXRecord, 0, len(blocks))
	byKey := make(map[string]*bibTeXRecord, len(blocks))
	for _, block := range blocks {
		p := bibTeXFieldScanner{content: content, block: block, pos: 0, macros: macros, expansion: expansion, warnings: warnings}
		if block.entryType == "string" {
			definitions, err := p.fields()
			if err != nil {
				return nil, err
			}
			for name, value := range definitions {
				macros[name] = value
			}
			continue
		}
		key := p.key()
		fields, err := p.fields()
		if err != nil {
			return nil, err
		}
		record := &bibTeXRecord{entryType: block.entryType, fields: fields}
		if key != "" {
			byKey[strings.ToLower(key)] = record
		}
		if block.isRecord() {
			records = append(records, record)
		}
	}

	items := make([]map[string]any, 0, len(records))
	// Inheritance reads parents as written, so every record is resolved before
	// any of them is converted (conversion consumes the fields it maps).
	inheritance := bibTeXInheritance{byKey: byKey, done: map[*bibTeXRecord]map[string]string{}, expansion: expansion, warnings: warnings}
	for _, record := range records {
		if _, err := inheritance.fields(record, 0); err != nil {
			return nil, err
		}
	}
	for _, record := range records {
		item := bibTeXItemFromFields(record.entryType, inheritance.done[record], warnings)
		addImportCollection(item, collection)
		items = append(items, item)
	}
	warnings.write(warn, "BibTeX field(s)")
	return items, nil
}

// bibTeXCrossrefFields are what a crossref child takes from its parent.
var bibTeXCrossrefFields = []string{"booktitle", "year", "date", "month", "editor", "publisher", "address", "location", "series", "volume", "isbn", "issn", "organization", "edition"}

type bibTeXInheritance struct {
	byKey map[string]*bibTeXRecord
	// done holds each record's result, nil while it is being resolved.
	done      map[*bibTeXRecord]map[string]string
	expansion *bibTeXExpansion
	warnings  *importWarnings
}

// fields returns the record's fields with those its xdata and crossref parents
// lend it. The record's own values always win.
func (b *bibTeXInheritance) fields(record *bibTeXRecord, depth int) (map[string]string, error) {
	if fields := b.done[record]; fields != nil {
		return fields, nil
	}
	b.done[record] = nil
	fields := make(map[string]string, len(record.fields))
	for name, value := range record.fields {
		if name != "crossref" && name != "xdata" {
			fields[name] = value
		}
	}
	lentBytes := 0
	inherit := func(name, value string) {
		if _, ok := fields[name]; !ok && value != "" {
			fields[name] = value
			lentBytes += len(name) + len(value) + 32 // about what a map entry takes
		}
	}
	// parentOf returns nil without an error for a parent that is missing, too
	// far away or a child of this record.
	parentOf := func(field, key string) (*bibTeXRecord, map[string]string, error) {
		parent := b.byKey[strings.ToLower(strings.TrimSpace(key))]
		fields, started := b.done[parent]
		if parent == nil || started && fields == nil || depth == bibTeXMaxParents {
			b.warnings.skip(field)
			return nil, nil, nil
		}
		fields, err := b.fields(parent, depth+1)
		return parent, fields, err
	}
	if keys, ok := record.fields["xdata"]; ok {
		for key := range strings.SplitSeq(keys, ",") {
			_, lent, err := parentOf("xdata", key)
			if err != nil {
				return nil, err
			}
			for name, value := range lent {
				inherit(name, value)
			}
			// Reading a parent costs as much as inheriting from it.
			if err := b.expansion.add(32 * len(lent)); err != nil {
				return nil, err
			}
		}
	}
	if key, ok := record.fields["crossref"]; ok {
		parent, lent, err := parentOf("crossref", key)
		if err != nil {
			return nil, err
		}
		if parent != nil {
			switch parent.entryType {
			case "book", "mvbook", "collection", "mvcollection", "proceedings", "mvproceedings", "reference":
				inherit("booktitle", lent["title"])
			}
			dated := fields["date"] != "" || fields["year"] != ""
			for _, name := range bibTeXCrossrefFields {
				if dated && (name == "date" || name == "year" || name == "month") {
					continue // one date never mixes parts of two records
				}
				inherit(name, lent[name])
			}
		}
	}
	b.done[record] = fields
	return fields, b.expansion.add(lentBytes)
}

// bibTeXFieldScanner reads the "name = value" list of one block.
type bibTeXFieldScanner struct {
	content   string
	block     bibTeXBlock
	pos       int
	macros    map[string]string
	expansion *bibTeXExpansion
	warnings  *importWarnings
	entryKey  string
}

func (p *bibTeXFieldScanner) malformed(format string, args ...any) error {
	entry := "@" + p.block.entryType
	if p.entryKey != "" {
		entry += fmt.Sprintf(" %q", p.entryKey)
	}
	line := lineNumber(p.content, p.block.offset+min(p.pos, len(p.block.body)))
	return fmt.Errorf("malformed BibTeX entry %s (line %d): %s", entry, line, fmt.Sprintf(format, args...))
}

// key consumes the citation key. A block that starts with a field has none.
func (p *bibTeXFieldScanner) key() string {
	end := strings.IndexAny(p.block.body, ",=")
	if end < 0 {
		end = len(p.block.body)
	} else if p.block.body[end] == '=' {
		return ""
	}
	p.pos = end
	p.entryKey = strings.TrimSpace(p.block.body[:end])
	return p.entryKey
}

func (p *bibTeXFieldScanner) skipSpace() {
	p.pos = skipSpace(p.block.body, p.pos)
}

// word reads up to the next delimiter.
func (p *bibTeXFieldScanner) word() string {
	body, start := p.block.body, p.pos
	for p.pos < len(body) && !strings.ContainsRune(" \t\r\n=,#{}\"", rune(body[p.pos])) {
		p.pos++
	}
	return body[start:p.pos]
}

// fields reads the rest of the block. Only braces and quotes delimit a value.
func (p *bibTeXFieldScanner) fields() (map[string]string, error) {
	body := p.block.body
	fields := make(map[string]string)
	for {
		p.skipSpace()
		if p.pos >= len(body) {
			return fields, nil
		}
		switch body[p.pos] {
		case ',':
			p.pos++
			continue
		case '%':
			// A commented-out field line.
			if end := strings.IndexAny(body[p.pos:], "\r\n"); end >= 0 {
				p.pos += end
			} else {
				p.pos = len(body)
			}
			continue
		}
		name := strings.ToLower(p.word())
		if name == "" {
			return nil, p.malformed("expected a field name")
		}
		p.skipSpace()
		if p.pos >= len(body) || body[p.pos] != '=' {
			return nil, p.malformed("expected \"=\" after %q", name)
		}
		p.pos++
		value, defined, err := p.value(name)
		if err != nil {
			return nil, err
		}
		if defined {
			fields[name] = value
		}
		p.skipSpace()
		if p.pos < len(body) && body[p.pos] != ',' {
			return nil, p.malformed("missing comma after field %q", name)
		}
	}
}

// value reads one value, a "#" concatenation of braced, quoted and bare
// tokens. defined is false when it uses a macro nothing defined: the field is
// then omitted, because the macro's name is not its value.
func (p *bibTeXFieldScanner) value(name string) (value string, defined bool, err error) {
	body := p.block.body
	var parts strings.Builder
	defined = true
	for {
		p.skipSpace()
		switch {
		case p.pos < len(body) && body[p.pos] == '{':
			end, err := findMatchingBrace(body, p.pos)
			if err != nil {
				return "", false, p.malformed("unbalanced braces in field %q", name)
			}
			parts.WriteString(body[p.pos+1 : end])
			p.pos = end + 1
		case p.pos < len(body) && body[p.pos] == '"':
			end := closingQuote(body, p.pos)
			if end < 0 {
				return "", false, p.malformed("unterminated quote in field %q", name)
			}
			parts.WriteString(body[p.pos+1 : end])
			p.pos = end + 1
		default:
			token := p.word()
			if token == "" {
				return "", false, p.malformed("missing value for field %q", name)
			}
			if token[0] >= '0' && token[0] <= '9' {
				parts.WriteString(token)
			} else if expanded, ok := p.macros[strings.ToLower(token)]; ok {
				if err := p.expansion.add(len(expanded)); err != nil {
					return "", false, err
				}
				parts.WriteString(expanded)
			} else {
				p.warnings.undefinedMacro(token)
				defined = false
			}
		}
		p.skipSpace()
		if p.pos >= len(body) || body[p.pos] != '#' {
			return parts.String(), defined, nil
		}
		p.pos++
	}
}

// closingQuote returns the index of the quote that closes the one at open: the
// next one at brace depth 0.
func closingQuote(s string, open int) int {
	depth := 0
	for i := open + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
		case '"':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func bibTeXItemType(entryType string) string {
	switch entryType {
	case "article":
		return "journalArticle"
	case "book", "mvbook", "booklet", "collection", "mvcollection", "proceedings", "mvproceedings", "reference":
		return "book"
	case "incollection", "inbook", "suppbook", "suppcollection", "inreference":
		return "bookSection"
	case "inproceedings", "conference":
		return "conferencePaper"
	case "phdthesis", "mastersthesis", "thesis":
		return "thesis"
	case "techreport", "report":
		return "report"
	case "online", "electronic", "www", "webpage":
		return "webpage"
	case "unpublished":
		return "manuscript"
	case "patent":
		return "patent"
	case "software":
		return "computerProgram"
	case "dataset":
		return "dataset"
	default:
		return "document"
	}
}

// bibTeXItemFromFields maps one entry. It takes every field it maps out of
// fields and reports what is left.
func bibTeXItemFromFields(entryType string, fields map[string]string, warnings *importWarnings) map[string]any {
	itemType := bibTeXItemType(entryType)
	item := map[string]any{"itemType": itemType}
	take := func(name string) string {
		value := fields[name]
		delete(fields, name)
		return value
	}
	text := func(name string) string { return decodeLaTeX(take(name)) }
	verbatim := func(name string) string { return decodeLaTeXVerbatim(take(name)) }
	// set places the first of the named fields that has a value; a second
	// name whose value has no room is reported.
	set := func(base string, names ...string) {
		for _, name := range names {
			if !setImportField(item, base, text(name)) {
				warnings.skip(name)
			}
		}
	}

	set("title", "title")
	set("shortTitle", "shorttitle")
	var creators []map[string]any
	for _, role := range []string{"author", "editor", "translator"} {
		creators = append(creators, parseBibTeXCreators(take(role), importCreatorType(itemType, role), warnings)...)
	}
	if len(creators) > 0 {
		item["creators"] = creators
	}
	setBibTeXDate(item, text, warnings)
	set("publicationTitle", "journaltitle", "journal", "booktitle")

	// Volume comes before number and series: a book's number is its number in
	// the series.
	set("volume", "volume")
	switch number := text("number"); {
	case number == "":
	case itemType == "report" || itemType == "patent" || itemType == "dataset":
		setImportField(item, "number", number)
	case itemType == "book" || itemType == "bookSection":
		setImportField(item, "seriesNumber", number)
	default:
		setImportField(item, "issue", number)
	}
	set("issue", "issue")
	if pages := strings.NewReplacer("—", "-", "–", "-").Replace(text("pages")); pages != "" {
		setImportField(item, "pages", pages)
	}
	set("numPages", "pagetotal")
	set("series", "series")
	set("edition", "edition")
	for _, name := range []string{"publisher", "school", "institution", "organization"} {
		value := text(name)
		if !setImportField(item, "publisher", value) {
			addImportExtra(item, strings.ToUpper(name[:1])+name[1:]+": "+value)
		}
	}
	set("place", "address", "location")
	set("abstractNote", "abstract")
	set("language", "language", "langid")
	set("version", "version")

	switch entryType {
	case "phdthesis":
		setImportField(item, "type", "PhD thesis")
	case "mastersthesis":
		setImportField(item, "type", "Master's thesis")
	}
	if kind := text("type"); kind != "" {
		// BibLaTeX names the thesis and report kinds with keywords.
		switch kind {
		case "phdthesis":
			kind = "PhD thesis"
		case "mathesis":
			kind = "Master's thesis"
		case "techreport":
			kind = "Technical report"
		}
		if importFieldFor(itemType, "type") == "" {
			warnings.skip("type")
		} else {
			// An explicit type replaces the one the entry type implies.
			delete(item, importFieldFor(itemType, "type"))
			setImportField(item, "type", kind)
		}
	}

	if doi := verbatim("doi"); doi != "" {
		setImportField(item, "DOI", doi)
	}
	for _, id := range []string{"isbn", "issn", "pmid"} {
		if value := text(id); value != "" {
			setImportField(item, strings.ToUpper(id), value)
		}
	}
	link, more := splitBibTeXURLs(take("url"))
	setImportField(item, "url", decodeLaTeXVerbatim(link))
	for _, extra := range more {
		addImportExtra(item, "URL: "+decodeLaTeXVerbatim(extra))
	}
	if how := take("howpublished"); how != "" {
		link := bibTeXLinkPattern.FindStringSubmatch(how)
		if link == nil || !setImportField(item, "url", decodeLaTeXVerbatim(link[1]+link[2])) || link[0] != how {
			addImportExtra(item, "How Published: "+decodeLaTeX(how))
		}
	}
	if accessed := text("urldate"); bibTeXAccessDatePattern.MatchString(accessed) {
		setImportField(item, "accessDate", accessed)
	} else if accessed != "" {
		// Zotero rejects a record whose accessDate is not an ISO date.
		addImportExtra(item, "Accessed: "+accessed)
	}
	if eprint := verbatim("eprint"); eprint != "" {
		archive := text("archiveprefix")
		if archive == "" {
			archive = text("eprinttype")
		}
		switch {
		case strings.EqualFold(archive, "arxiv"):
			archive = "arXiv"
		case archive == "":
			archive = "eprint"
		}
		addImportExtra(item, archive+": "+eprint)
	}
	if chapter := text("chapter"); chapter != "" {
		addImportExtra(item, "Chapter: "+chapter)
	}
	addImportExtra(item, text("note"))
	if raw := take("keywords"); raw != "" {
		seen := map[string]bool{}
		keywords, separator := decodeLaTeX(raw), ","
		switch {
		case strings.Contains(keywords, ";"):
			separator = ";"
		case !strings.Contains(keywords, ",") && strings.Contains(raw, "\n"):
			// EndNote writes one keyword to a line.
			keywords = ""
			for line := range strings.Lines(raw) {
				addImportTag(item, seen, decodeLaTeX(line))
			}
		}
		for keyword := range strings.SplitSeq(keywords, separator) {
			addImportTag(item, seen, keyword)
		}
	}
	for name := range fields {
		warnings.skip(name)
	}
	return finishImportItem(item)
}

var bibTeXNextURL = regexp.MustCompile(`(?i)[\s,;]+https?://`)

// splitBibTeXURLs returns the first URL of a url field and any others. EndNote
// writes several to a field, and joined they are no URL at all.
func splitBibTeXURLs(raw string) (first string, more []string) {
	at := bibTeXNextURL.FindStringIndex(raw)
	if at == nil || strings.Trim(raw[:at[0]], "{} \t\r\n") == "" {
		return raw, nil
	}
	raw = strings.Trim(raw, "{} \t\r\n")
	for {
		at := bibTeXNextURL.FindStringIndex(raw)
		if at == nil {
			break
		}
		more = append(more, raw[:at[0]])
		raw = strings.TrimLeft(raw[at[0]:], ",; \t\r\n")
	}
	more = append(more, raw)
	return more[0], more[1:]
}

// setBibTeXDate prefers BibLaTeX's date, then year with month and day as an
// ISO date.
func setBibTeXDate(item map[string]any, text func(string) string, warnings *importWarnings) {
	if date := text("date"); date != "" {
		setImportField(item, "date", date)
		// year and month repeat what date says.
		text("year")
		text("month")
		return
	}
	year, month, day := text("year"), text("month"), text("day")
	if year == "" {
		if month != "" {
			warnings.skip("month")
		}
		if day != "" {
			warnings.skip("day")
		}
		return
	}
	date := year
	number := bibTeXMonthNumber(month)
	if _, err := strconv.Atoi(year); err == nil && number > 0 {
		date = fmt.Sprintf("%s-%02d", year, number)
		if d, err := strconv.Atoi(day); err == nil && d >= 1 && d <= 31 {
			date = fmt.Sprintf("%s-%02d", date, d)
			day = ""
		}
	} else if month != "" {
		warnings.skip("month")
	}
	if day != "" {
		warnings.skip("day")
	}
	setImportField(item, "date", date)
}

func bibTeXMonthNumber(month string) int {
	month = strings.TrimSuffix(strings.TrimSpace(month), ".")
	if number, err := strconv.Atoi(month); err == nil {
		if number >= 1 && number <= 12 {
			return number
		}
		return 0
	}
	for i, name := range bibTeXMonths {
		if strings.EqualFold(month, name) || strings.EqualFold(month, name[:3]) {
			return i + 1
		}
	}
	return 0
}

// parseBibTeXCreators reads a BibTeX name list. A name wrapped whole in braces
// is an institution, kept as one single-field creator.
func parseBibTeXCreators(raw, creatorType string, warnings *importWarnings) []map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := splitBibTeXNames(strings.Join(strings.Fields(raw), " "))
	creators := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.EqualFold(part, "others") {
			warnings.others = true
			continue
		}
		first, last := "", part
		if !protectedBibTeXName(part) {
			first, last = splitBibTeXName(part)
		}
		if creator := importCreator(creatorType, decodeLaTeX(first), decodeLaTeX(last)); creator != nil {
			creators = append(creators, creator)
		}
	}
	return creators
}

// splitAtBraceDepth0 cuts s wherever separator matches outside braces;
// separator returns the length of the match at the start of its argument.
func splitAtBraceDepth0(s string, separator func(string) int) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 {
				continue
			}
			if n := separator(s[i:]); n > 0 {
				parts = append(parts, s[start:i])
				start = i + n
				i = start - 1
			}
		}
	}
	return append(parts, s[min(start, len(s)):])
}

// splitBibTeXNames splits on the word "and" at brace depth 0.
func splitBibTeXNames(raw string) []string {
	return splitAtBraceDepth0(raw, func(rest string) int {
		if strings.IndexByte(" \t\r\n", rest[0]) < 0 {
			return 0
		}
		return len(bibTeXAuthorSplitPattern.FindString(rest))
	})
}

// splitBibTeXName applies BibTeX's three name forms, "First von Last",
// "von Last, First" and "von Last, Jr, First". Zotero has no suffix field, so
// the suffix stays with the last name.
func splitBibTeXName(raw string) (first, last string) {
	commas := splitAtBraceDepth0(raw, func(rest string) int {
		if rest[0] == ',' {
			return 1
		}
		return 0
	})
	switch len(commas) {
	case 1:
	case 2:
		return commas[1], commas[0]
	default:
		last = strings.TrimSpace(commas[0])
		if suffix := strings.TrimSpace(commas[1]); suffix != "" {
			last += ", " + suffix
		}
		return strings.Join(commas[2:], ","), last
	}
	var words []string
	for _, word := range splitAtBraceDepth0(raw, func(rest string) int {
		// One byte is not a rune: 0xA0 also ends the letter "à".
		if strings.IndexByte("~ \t\r\n", rest[0]) >= 0 {
			return 1
		}
		return 0
	}) {
		if word != "" {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return "", ""
	}
	// The last name starts at the first lowercase ("von") word, else it is the
	// last word.
	start := len(words) - 1
	for i, word := range words[:len(words)-1] {
		if isBibTeXVonWord(word) {
			start = i
			break
		}
	}
	return strings.Join(words[:start], " "), strings.Join(words[start:], " ")
}

// isBibTeXVonWord reports whether a name word starts in lowercase. A braced
// group has no case, except an accented letter such as {\'e}.
func isBibTeXVonWord(word string) bool {
	if strings.HasPrefix(word, "{") && !strings.HasPrefix(word, `{\`) {
		return false
	}
	for _, r := range decodeLaTeX(word) {
		if unicode.IsLetter(r) {
			return unicode.IsLower(r)
		}
	}
	return false
}

// protectedBibTeXName reports whether raw is one braced group.
func protectedBibTeXName(raw string) bool {
	if len(raw) < 2 || raw[0] != '{' || raw[1] == '\\' {
		return false
	}
	end, err := findMatchingBrace(raw, 0)
	return err == nil && end == len(raw)-1
}
