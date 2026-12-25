// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
)

var dateYearPattern = regexp.MustCompile(`\b(1[5-9]\d{2}|20\d{2})\b`)

type itemNoteMetadata struct {
	Title    string
	Authors  []string
	Year     string
	DOI      string
	Abstract string
	CiteKey  string
	// Library is the "users/<id>" or "groups/<id>" that annotation links name.
	Library string
}

func newItemsNoteTemplateCmd(flags *rootFlags) *cobra.Command {
	var flagFormat string

	cmd := &cobra.Command{
		Use:   "note-template <itemKey>",
		Short: "Generate a markdown reading-note template for an item",
		Example: `  zotio items note-template ABCD2345
  zotio items note-template ABCD2345 --format obsidian
  zotio items note-template ABCD2345 --format logseq --json`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			format := strings.ToLower(strings.TrimSpace(flagFormat))
			if format == "" {
				format = "standard"
			}
			switch format {
			case "standard", "obsidian", "logseq":
			default:
				return usageErr(fmt.Errorf("invalid --format value %q: must be standard, obsidian, or logseq", flagFormat))
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			path := replacePathParam("/items/{itemKey}", "itemKey", args[0])
			data, provenance, err := resolveRead(cmd.Context(), c, flags, "items", false, path, nil, nil)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			meta, err := noteMetadataFromItem(data)
			if err != nil {
				return err
			}

			anns, err := noteTemplateAnnotations(cmd, c, flags, args[0], data, provenance)
			if err != nil {
				var ce *cliError
				if errors.As(err, &ce) {
					return err
				}
				return classifyAPIError(err, flags)
			}

			var out string
			switch format {
			case "standard":
				out = renderStandardNoteTemplate(meta, anns, false, time.Now())
			case "obsidian":
				out = renderStandardNoteTemplate(meta, anns, true, time.Now())
			default:
				out = renderLogseqNoteTemplate(meta, anns, time.Now())
			}
			return printTextPayload(cmd, flags, format, out)
		},
	}
	cmd.Flags().StringVar(&flagFormat, "format", "standard", "Template format: standard, obsidian, or logseq")

	return cmd
}

// noteTemplateAnnotations pins the annotation read to the source that supplied
// the item metadata. In auto mode this prevents a live item from being combined
// with stale mirror annotations, while preserving local fallback when the item
// read already fell back to the mirror.
func noteTemplateAnnotations(cmd *cobra.Command, c *client.Client, flags *rootFlags, itemKey string, item json.RawMessage, provenance DataProvenance) ([]annotationSummary, error) {
	switch provenance.Source {
	case "local":
		db, err := openStoreForRead(cmd.Context(), "zotio")
		if err != nil {
			return nil, preconditionErr(fmt.Errorf("opening local database: %w\nRun '%s' first.", err, syncCommandFor("zotio sync")))
		}
		if db == nil {
			return nil, preconditionErr(fmt.Errorf("no local data. Run '%s' first", syncCommandFor("zotio sync")))
		}
		defer db.Close()
		annByKey, err := db.AnnotationsForItems([]string{itemKey})
		if err != nil {
			return nil, fmt.Errorf("querying annotations: %w", err)
		}
		return annotationSummariesSorted(annByKey[itemKey]), nil

	case "live":
		liveFlags := *flags
		liveFlags.dataSource = "live"
		parent, err := decodeZoteroItem(item)
		if err != nil {
			return nil, err
		}
		annotationItems, err := newAnnotationReader(cmd, flags, &liveFlags, c).childAnnotations(cmd.Context(), itemKey, parent)
		if err != nil {
			return nil, fmt.Errorf("reading annotations for %s: %w", itemKey, err)
		}

		annotations := annotationSummariesFromItems(annotationItems)
		sort.SliceStable(annotations, func(i, j int) bool {
			pi, pj := annotationPageNum(annotations[i].Page), annotationPageNum(annotations[j].Page)
			if pi != pj {
				return pi < pj
			}
			return annotations[i].DateAdded < annotations[j].DateAdded
		})
		return annotations, nil

	default:
		return nil, fmt.Errorf("unsupported note-template data source %q", provenance.Source)
	}
}

func noteMetadataFromItem(raw json.RawMessage) (itemNoteMetadata, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return itemNoteMetadata{}, fmt.Errorf("parsing item response: %w", err)
	}
	dataObj, ok := obj["data"].(map[string]any)
	if !ok {
		dataObj = obj
	}

	title, _ := stringValue(dataObj["title"])
	doi, _ := stringValue(dataObj["DOI"])
	abstractNote, _ := stringValue(dataObj["abstractNote"])
	extra, _ := stringValue(dataObj["extra"])
	date, _ := stringValue(dataObj["date"])

	meta := itemNoteMetadata{
		Title:    title,
		Authors:  noteAuthors(dataObj["creators"]),
		Year:     yearFromDate(date),
		DOI:      doi,
		Abstract: strings.TrimSpace(abstractNote),
		// One parser for "what is this item's citekey": resolveCiteKey reads
		// the citationKey field first and falls back to both Extra spellings.
		CiteKey: resolveCiteKey(jsonStringFieldFromMap(dataObj, "citationKey"), extra),
		Library: itemRelationLibrary(raw, activeGroupIDLocked()),
	}
	return meta, nil
}

// noteAuthors names up to three authors, or creators of another role when the
// item has no author, as annotations export does.
func noteAuthors(raw any) []string {
	creators, ok := raw.([]any)
	if !ok {
		return nil
	}
	var authors, others []string
	for _, creator := range creators {
		creatorObj, ok := creator.(map[string]any)
		if !ok {
			continue
		}
		lastName, _ := stringValue(creatorObj["lastName"])
		firstName, _ := stringValue(creatorObj["firstName"])
		name, _ := stringValue(creatorObj["name"])
		displayName := formatCreatorDisplayName(lastName, firstName, name)
		if displayName == "" {
			continue
		}
		if role, _ := stringValue(creatorObj["creatorType"]); role == "" || strings.EqualFold(role, "author") {
			authors = append(authors, displayName)
		} else {
			others = append(others, displayName)
		}
	}
	if len(authors) == 0 {
		authors = others
	}
	return authors[:min(len(authors), 3)]
}

func yearFromDate(date string) string {
	return dateYearPattern.FindString(date)
}

func renderStandardNoteTemplate(meta itemNoteMetadata, anns []annotationSummary, obsidian bool, now time.Time) string {
	authors := meta.Authors
	if obsidian {
		authors = wikilinkAuthors(authors)
	}
	abstract := sanitizeManagedFenceMarkers(meta.Abstract)
	if abstract == "" {
		abstract = "(no abstract)"
	}

	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "title: %s\n", strconv.Quote(meta.Title))
	fmt.Fprintf(&b, "authors: %s\n", yamlStringArray(authors))
	if meta.Year == "" {
		b.WriteString("year:\n")
	} else {
		fmt.Fprintf(&b, "year: %s\n", strconv.Quote(meta.Year))
	}
	// Quote Zotero-derived frontmatter scalars so DOI/citekey punctuation cannot
	// alter YAML.
	fmt.Fprintf(&b, "doi: %s\n", strconv.Quote(meta.DOI))
	fmt.Fprintf(&b, "cite_key: %s\n", strconv.Quote(meta.CiteKey))
	b.WriteString("tags: []\n")
	fmt.Fprintf(&b, "date_read: %s\n", now.Format("2006-01-02"))
	b.WriteString("---\n\n")
	b.WriteString("## Abstract\n\n")
	b.WriteString(abstract)
	b.WriteString("\n\n## Key Points\n\n-\n\n")
	b.WriteString("## Annotations\n\n")
	b.WriteString(renderNoteTemplateAnnotationBlock(meta.Library, anns, ""))
	b.WriteString("\n\n## Notes\n")
	return b.String()
}

func renderLogseqNoteTemplate(meta itemNoteMetadata, anns []annotationSummary, now time.Time) string {
	abstract := sanitizeManagedFenceMarkers(meta.Abstract)
	if abstract == "" {
		abstract = "(no abstract)"
	}
	authors := wikilinkAuthors(meta.Authors)

	var b strings.Builder
	// Logseq properties are one-line fields, so collapse Zotero-derived property
	// values.
	fmt.Fprintf(&b, "- title:: %s\n", logseqPropScalar(meta.Title))
	if len(authors) > 0 {
		fmt.Fprintf(&b, "- authors:: %s\n", logseqPropScalar(strings.Join(authors, ", ")))
	} else {
		b.WriteString("- authors::\n")
	}
	fmt.Fprintf(&b, "- year:: %s\n", logseqPropScalar(meta.Year))
	fmt.Fprintf(&b, "- doi:: %s\n", logseqPropScalar(meta.DOI))
	fmt.Fprintf(&b, "- cite_key:: %s\n", logseqPropScalar(meta.CiteKey))
	b.WriteString("- tags::\n")
	fmt.Fprintf(&b, "- date_read:: %s\n", now.Format("2006-01-02"))
	b.WriteString("- ## Abstract\n")
	// Indent continuation lines so they stay inside the Abstract block and a
	// "- " line does not become a block of its own.
	abstract = strings.ReplaceAll(strings.ReplaceAll(abstract, "\r\n", "\n"), "\r", "\n")
	fmt.Fprintf(&b, "  - %s\n", strings.ReplaceAll(abstract, "\n", "\n    "))
	b.WriteString("- ## Key Points\n")
	b.WriteString("  - \n")
	b.WriteString("- ## Annotations\n")
	b.WriteString(renderNoteTemplateAnnotationBlock(meta.Library, anns, "  "))
	b.WriteString("\n- ## Notes\n")
	b.WriteString("  - \n")
	return b.String()
}

func renderNoteTemplateAnnotationBlock(library string, anns []annotationSummary, prefix string) string {
	block := vaultAnnBegin + "\n" + vaultAnnEnd
	if len(anns) > 0 {
		block = renderAnnotationBlockIn(library, anns)
	}
	if prefix == "" {
		return block
	}
	return prefix + strings.ReplaceAll(block, "\n", "\n"+prefix)
}

func yamlStringArray(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, strconv.Quote(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func wikilinkAuthors(authors []string) []string {
	out := make([]string, 0, len(authors))
	for _, author := range authors {
		out = append(out, "[["+author+"]]")
	}
	return out
}
