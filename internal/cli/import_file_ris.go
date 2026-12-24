// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"io"
	"iter"
	"regexp"
	"strconv"
	"strings"
)

// risLinePattern is a tag line: an uppercase two-character tag, whitespace and
// "-". Anything looser reads wrapped prose ("Er-doped", "AU-rich") as a tag.
var risLinePattern = regexp.MustCompile(`^([A-Z][A-Z0-9])[ \t]+-(.*)$`)

var risISSNPattern = regexp.MustCompile(`^\d{4}-?\d{3}[\dXx]\b`)

type risField struct{ tag, value string }

// parseRISLine splits a RIS tag line ("TI  - value") into tag and value.
func parseRISLine(line string) (string, string, bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, utf8BOM))
	if line == "ER" {
		return line, "", true
	}
	match := risLinePattern.FindStringSubmatch(line)
	if match == nil {
		return "", "", false
	}
	return match[1], strings.TrimSpace(match[2]), true
}

// risLines yields the lines of a file with any line end: LF, CRLF or a bare CR.
func risLines(content string) iter.Seq[string] {
	return strings.FieldsFuncSeq(content, func(r rune) bool { return r == '\n' || r == '\r' })
}

// risTextTags are the tags whose value an exporter may wrap over more lines.
var risTextTags = map[string]bool{
	"TI": true, "T1": true, "T2": true, "T3": true, "BT": true, "JO": true,
	"JF": true, "JA": true, "J2": true, "AB": true, "N1": true, "N2": true,
	"PB": true, "CY": true,
}

func parseRISItems(content, collection string, warn io.Writer) ([]map[string]any, error) {
	items := make([]map[string]any, 0)
	warnings := &importWarnings{}
	var itemType string
	var fields []risField
	open := false

	// wrapped holds the further lines of the last field's value.
	var wrapped []string
	endValue := func() {
		if len(wrapped) > 0 {
			last := &fields[len(fields)-1]
			last.value = strings.TrimSpace(last.value + " " + strings.Join(wrapped, " "))
			wrapped = wrapped[:0]
		}
	}
	flush := func() {
		endValue()
		if !open {
			return
		}
		item := risItemFromFields(itemType, fields, warnings)
		addImportCollection(item, collection)
		items = append(items, item)
		open = false
	}

	// continuable is set while the preceding tag line's value may wrap.
	continuable := false
	for line := range risLines(content) {
		tag, value, ok := parseRISLine(line)
		if !ok {
			text := strings.TrimSpace(line)
			if text == "" || !open || len(fields) == 0 {
				continue
			}
			last := &fields[len(fields)-1]
			if continuable {
				wrapped = append(wrapped, text)
			} else if last.tag == "KW" {
				// EndNote writes one KW tag and then a keyword per line.
				fields = append(fields, risField{"KW", text})
			} else {
				warnings.skip("wrapped line after " + last.tag)
			}
			continue
		}
		switch tag {
		case "TY":
			flush()
			itemType, fields, open = risItemType(value), fields[:0], true
		case "ER":
			flush()
		default:
			// A tagged line outside a TY..ER record is not a record: only TY
			// starts one, matching countImportFileRecords.
			if open {
				endValue()
				fields = append(fields, risField{tag, value})
				continuable = risTextTags[tag]
			}
		}
	}
	flush()
	warnings.write(warn, "RIS tag(s)")
	return items, nil
}

func risItemType(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "JOUR", "JFULL", "EJOUR", "ABST", "INPR":
		return "journalArticle"
	case "MGZN":
		return "magazineArticle"
	case "NEWS":
		return "newspaperArticle"
	case "BOOK", "EBOOK", "EDBOOK":
		return "book"
	case "CHAP", "ECHAP":
		return "bookSection"
	case "CONF", "CPAPER":
		return "conferencePaper"
	case "THES":
		return "thesis"
	case "RPRT":
		return "report"
	case "ELEC", "WEB":
		return "webpage"
	case "SLIDE":
		return "presentation"
	case "UNPB", "MANSCPT":
		return "manuscript"
	case "PAT":
		return "patent"
	case "COMP":
		return "computerProgram"
	case "DATA":
		return "dataset"
	default:
		return "document"
	}
}

// risContainerTags rank the tags that can name the container, full names
// before abbreviations.
var risContainerTags = []string{"JF", "T2", "JO", "BT", "J2", "JA"}

var risRoles = map[string]string{"AU": "author", "A1": "author", "A2": "editor", "ED": "editor", "A3": "seriesEditor", "A4": "translator"}

// risBaseFields are the tags that fill one field as written.
var risBaseFields = map[string]string{
	"TI": "title", "T1": "title", "ST": "shortTitle", "AB": "abstractNote", "N2": "abstractNote",
	"DO": "DOI", "VL": "volume", "IS": "issue", "PB": "publisher", "CY": "place",
	"LA": "language", "ET": "edition", "T3": "series", "AN": "archiveLocation",
}

func risItemFromFields(itemType string, fields []risField, warnings *importWarnings) map[string]any {
	item := map[string]any{"itemType": itemType}
	var creators []map[string]any
	var startPage, endPage, date string
	datePrecision := -1
	containers := make(map[string]string)
	seenTags := map[string]bool{}
	var links []risField

	for _, field := range fields {
		tag, value := field.tag, field.value
		if value == "" {
			continue
		}
		set := func(base string) {
			if !setImportField(item, base, value) {
				warnings.skip(tag)
			}
		}
		switch tag {
		case "AU", "A1", "A2", "ED", "A3", "A4":
			if creator := parseRISCreator(value, importCreatorType(itemType, risRoles[tag])); creator != nil {
				creators = append(creators, creator)
			}
		case "PY", "Y1", "DA":
			parsed, precision := risDate(value)
			// The most precise date wins; DA wins a tie.
			if precision > datePrecision || precision == datePrecision && tag == "DA" {
				date, datePrecision = parsed, precision
			}
		case "JF", "T2", "JO", "BT", "J2", "JA":
			if containers[tag] == "" {
				containers[tag] = value
			} else if containers[tag] != value {
				warnings.skip(tag)
			}
		case "SP":
			startPage = value
		case "EP":
			endPage = value
		case "SN":
			switch {
			case risISSNPattern.MatchString(value):
				set("ISSN")
			case isRISISBN(value):
				set("ISBN")
			case itemType == "report" || itemType == "patent":
				set("number")
			case itemType == "book" || itemType == "bookSection":
				set("ISBN")
			default:
				set("ISSN")
			}
		case "KW":
			addImportTag(item, seenTags, value)
		case "N1":
			addImportExtra(item, value)
		case "M3":
			if importFieldFor(itemType, "type") == "" {
				warnings.skip(tag)
			} else {
				set("type")
			}
		case "ID":
			// The exporting database's own record label, not metadata.
		case "UR", "L1", "L2", "LK":
			links = append(links, field)
		default:
			if base, ok := risBaseFields[tag]; ok {
				set(base)
			} else {
				warnings.skip(tag)
			}
		}
	}

	// UR is the record's address; the link tags stand in only when they are
	// web addresses, not local file paths.
	for _, onlyUR := range []bool{true, false} {
		for _, link := range links {
			if (link.tag == "UR") != onlyUR {
				continue
			}
			web := strings.HasPrefix(link.value, "http://") || strings.HasPrefix(link.value, "https://")
			if !onlyUR && !web || !setImportField(item, "url", link.value) {
				warnings.skip(link.tag)
			}
		}
	}
	setRISContainers(item, containers, warnings)
	setImportField(item, "date", date)

	pages := startPage
	switch {
	case startPage == "":
		pages = endPage
	case endPage != "" && endPage != startPage && !strings.ContainsAny(startPage, "-–"):
		pages += "-" + endPage
	}
	if pages != "" {
		// A book has no page range: its SP is the page count.
		base := "pages"
		if itemType == "book" || itemType == "thesis" || itemType == "manuscript" {
			base = "numPages"
		}
		setImportField(item, base, strings.ReplaceAll(pages, "–", "-"))
	}
	if len(creators) > 0 {
		item["creators"] = creators
	}
	return finishImportItem(item)
}

// setRISContainers places the best container title. An abbreviation tag beside
// a full name is the journal abbreviation and never replaces it.
func setRISContainers(item map[string]any, containers map[string]string, warnings *importWarnings) {
	itemType := item["itemType"]
	used := ""
	// A book's BT is its own title and its T2 names the series.
	if itemType == "book" {
		if title := containers["BT"]; title != "" && setImportField(item, "title", title) {
			delete(containers, "BT")
		}
		if series := containers["T2"]; series != "" && setImportField(item, "series", series) {
			delete(containers, "T2")
		}
	}
	for _, tag := range risContainerTags {
		value := containers[tag]
		if value == "" {
			continue
		}
		switch {
		case used == "":
			used = value
			setImportField(item, "publicationTitle", value)
		case value == used:
		case tag == "J2" || tag == "JA":
			if !setImportField(item, "journalAbbreviation", value) {
				warnings.skip(tag)
			}
		default:
			warnings.skip(tag)
		}
	}
}

func isRISISBN(value string) bool {
	digits := 0
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9' || r == 'X' || r == 'x':
			digits++
		case r == '-' || r == ' ':
		default:
			// A qualifier such as "(hardback)" may follow the number.
			return digits == 10 || digits == 13
		}
	}
	return digits == 10 || digits == 13
}

// risDate reads "YYYY/MM/DD/other", with any trailing part empty, as an ISO
// date. precision counts the parts read; a value in another shape is kept as
// written with precision 0.
func risDate(value string) (string, int) {
	separator := "/"
	if !strings.Contains(value, separator) {
		separator = "-"
	}
	parts := strings.SplitN(value, separator, 4)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if _, err := strconv.Atoi(parts[0]); err != nil || len(parts[0]) != 4 {
		return value, 0
	}
	date, precision := parts[0], 1
	for i, limit := range []int{12, 31} {
		if len(parts) <= i+1 || parts[i+1] == "" {
			break
		}
		number, err := strconv.Atoi(parts[i+1])
		if err != nil || number < 1 || number > limit {
			return value, 0
		}
		date += fmt.Sprintf("-%02d", number)
		precision++
	}
	// "2020///Spring": the free text is all there is beyond the year.
	if precision == 1 && len(parts) == 4 && parts[3] != "" {
		date = parts[3] + " " + date
	}
	return date, precision
}

// parseRISCreator reads "Last, First, Suffix". RIS writes a person that way, so
// a name without a comma is kept whole, as Zotero's own import does: "World
// Health Organization" has no first name.
// Zotero has no suffix field, so the suffix stays with the last name.
func parseRISCreator(raw, creatorType string) map[string]any {
	last, rest, comma := strings.Cut(raw, ",")
	if !comma {
		return importCreator(creatorType, "", strings.Join(strings.Fields(raw), " "))
	}
	first, suffix, _ := strings.Cut(rest, ",")
	last = strings.TrimSpace(last)
	if suffix = strings.TrimSpace(suffix); suffix != "" {
		last += ", " + suffix
	}
	return importCreator(creatorType, first, last)
}
