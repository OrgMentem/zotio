// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Field placement for the local BibTeX and RIS parsers. A Web API create fails
// on a field or creator type the item type does not define, so every value
// goes through here.

package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// importTypeFields lists the fields of the Zotero schema (version 46) that each
// item type the local parsers emit can hold, beyond the fields every type takes
// (see importFieldFor). Volume, issue and pages come from
// itemTypeCitationFields.
var importTypeFields = map[string]string{
	"journalArticle":   "publicationTitle publisher place series seriesTitle journalAbbreviation DOI PMID ISSN archiveLocation",
	"magazineArticle":  "publicationTitle publisher place ISSN DOI archiveLocation",
	"newspaperArticle": "publicationTitle publisher place edition ISSN DOI archiveLocation",
	"book":             "series seriesNumber edition publisher place numPages ISBN DOI ISSN archiveLocation",
	"bookSection":      "bookTitle series seriesNumber edition publisher place ISBN DOI ISSN archiveLocation",
	"conferencePaper":  "proceedingsTitle publisher place series seriesNumber DOI ISBN ISSN archiveLocation",
	"thesis":           "thesisType university place series seriesNumber numPages DOI ISBN ISSN archiveLocation",
	"report":           "reportNumber reportType institution place seriesTitle seriesNumber DOI ISBN ISSN archiveLocation",
	"webpage":          "websiteTitle websiteType publisher place DOI",
	"document":         "type publisher place DOI archiveLocation",
	"manuscript":       "manuscriptType institution place numPages DOI archiveLocation",
	"patent":           "place patentNumber DOI",
	"computerProgram":  "seriesTitle versionNumber company place DOI ISBN archiveLocation",
	"dataset":          "identifier type versionNumber repository repositoryLocation DOI archiveLocation",
	"presentation":     "presentationType place series DOI",
}

// importBaseFields maps a base field to the name an item type gives it.
var importBaseFields = map[string]map[string]string{
	"publicationTitle": {"bookSection": "bookTitle", "conferencePaper": "proceedingsTitle", "webpage": "websiteTitle"},
	"publisher":        {"thesis": "university", "report": "institution", "manuscript": "institution", "computerProgram": "company", "dataset": "repository"},
	"place":            {"dataset": "repositoryLocation"},
	"number":           {"report": "reportNumber", "patent": "patentNumber", "dataset": "identifier"},
	"type":             {"thesis": "thesisType", "report": "reportType", "webpage": "websiteType", "manuscript": "manuscriptType", "presentation": "presentationType"},
	"date":             {"patent": "issueDate"},
	"series":           {"report": "seriesTitle", "computerProgram": "seriesTitle"},
}

// importExtraLabels names a value kept in Extra because its item type has no
// field for it.
var importExtraLabels = map[string]string{
	"publicationTitle": "Container", "publisher": "Publisher", "place": "Place",
	"number": "Number", "series": "Series", "seriesNumber": "Series Number",
	"edition": "Edition", "volume": "Volume", "issue": "Issue", "pages": "Pages",
	"numPages": "Number of Pages", "journalAbbreviation": "Journal Abbreviation",
	"language": "Language", "archiveLocation": "Accession Number", "version": "Version",
}

// importFieldFor returns the field of itemType that holds base, or "".
func importFieldFor(itemType, base string) string {
	switch base {
	case "title", "abstractNote", "url", "shortTitle", "accessDate":
		return base
	case "language":
		if itemType == "computerProgram" {
			return ""
		}
		return base
	case "date":
		if name := importBaseFields[base][itemType]; name != "" {
			return name
		}
		return base
	case "volume", "issue", "pages":
		volume, issue, pages := itemTypeCitationFields(itemType)
		if base == "volume" && volume || base == "issue" && issue || base == "pages" && pages {
			return base
		}
		return ""
	case "version":
		base = "versionNumber"
	}
	if name := importBaseFields[base][itemType]; name != "" {
		return name
	}
	if strings.Contains(" "+importTypeFields[itemType]+" ", " "+base+" ") {
		return base
	}
	return ""
}

// setImportField stores value in the field the item's type defines for base,
// or keeps it in Extra as "Name: value", the Zotero convention. The first
// value of a field wins; false reports that a different later one was not
// stored.
func setImportField(item map[string]any, base, value string) bool {
	value = strings.TrimSpace(value)
	if base == "DOI" {
		value = normalizeDOI(value)
	}
	if value == "" {
		return true
	}
	itemType, _ := item["itemType"].(string)
	field := importFieldFor(itemType, base)
	if field == "" {
		label := importExtraLabels[base]
		if label == "" {
			label = base
		}
		addImportExtra(item, label+": "+value)
		return true
	}
	if prior, ok := item[field]; ok {
		return prior == value
	}
	item[field] = value
	return true
}

// addImportExtra adds a line to Extra, which stays a builder until
// finishImportItem: a record can hold any number of notes.
func addImportExtra(item map[string]any, line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	extra, ok := item["extra"].(*strings.Builder)
	if ok {
		extra.WriteByte('\n')
	} else {
		extra = &strings.Builder{}
		item["extra"] = extra
	}
	extra.WriteString(line)
}

func finishImportItem(item map[string]any) map[string]any {
	if extra, ok := item["extra"].(*strings.Builder); ok {
		item["extra"] = extra.String()
	}
	return item
}

// importCreatorType maps a role to a creator type the item type accepts.
func importCreatorType(itemType, role string) string {
	switch role {
	case "author":
		switch itemType {
		case "patent":
			return "inventor"
		case "computerProgram":
			return "programmer"
		case "presentation":
			return "presenter"
		}
		return role
	case "editor":
		switch itemType {
		case "journalArticle", "book", "bookSection", "conferencePaper", "report", "document":
			return role
		}
	case "seriesEditor":
		switch itemType {
		case "book", "bookSection", "conferencePaper", "report":
			return role
		}
	case "translator":
		switch itemType {
		case "patent", "computerProgram", "presentation", "thesis", "dataset":
		default:
			return role
		}
	}
	return "contributor"
}

// importCreator builds a creator the way Zotero stores one: a first and a last
// name, or a single name for an organisation and a person with one name. The
// Web API refuses an item whose creator has only one of the two parts. It
// returns nil without a name.
func importCreator(creatorType, first, last string) map[string]any {
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	switch {
	case first != "" && last != "":
		return map[string]any{"creatorType": creatorType, "firstName": first, "lastName": last}
	case first+last != "":
		return map[string]any{"creatorType": creatorType, "name": first + last}
	}
	return nil
}

// addImportTag adds a tag once; seen holds the tags of the item so far.
func addImportTag(item map[string]any, seen map[string]bool, tag string) {
	tag = strings.TrimSpace(tag)
	if tag == "" || seen[tag] {
		return
	}
	seen[tag] = true
	tags, _ := item["tags"].([]map[string]any)
	item["tags"] = append(tags, map[string]any{"tag": tag})
}

func addImportCollection(item map[string]any, collection string) {
	collection = strings.TrimSpace(collection)
	if collection == "" {
		return
	}
	switch rawCollections := item["collections"].(type) {
	case []any:
		for _, rawCollection := range rawCollections {
			if existing, ok := rawCollection.(string); ok && existing == collection {
				return
			}
		}
		item["collections"] = append(rawCollections, collection)
	case []string:
		if slices.Contains(rawCollections, collection) {
			return
		}
		item["collections"] = append(rawCollections, collection)
	default:
		item["collections"] = []string{collection}
	}
}

// importWarnings collects what a parse did not import, so that each name is
// reported once per file.
type importWarnings struct {
	unmapped map[string]bool
	macros   map[string]bool
	others   bool
}

func (w *importWarnings) skip(name string) {
	if w.unmapped == nil {
		w.unmapped = make(map[string]bool)
	}
	w.unmapped[name] = true
}

func (w *importWarnings) undefinedMacro(name string) {
	if w.macros == nil {
		w.macros = make(map[string]bool)
	}
	w.macros[name] = true
}

func (w *importWarnings) write(out io.Writer, kind string) {
	if len(w.macros) > 0 {
		names := slices.Sorted(maps.Keys(w.macros))
		fmt.Fprintf(out, "warning: fields that use %d undefined @string macro(s) were omitted: %s\n", len(names), strings.Join(names, ", "))
	}
	if len(w.unmapped) > 0 {
		names := slices.Sorted(maps.Keys(w.unmapped))
		fmt.Fprintf(out, "warning: %d %s not imported: %s\n", len(names), kind, strings.Join(names, ", "))
	}
	if w.others {
		fmt.Fprintln(out, `warning: an "and others" author list is incomplete; "others" was not imported as a creator`)
	}
}
