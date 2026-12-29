// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// sortAnnotationsByPosition puts the annotations of one item in reading order.
// annotationSortIndex is Zotero's own position key: fixed-width numbers that
// sort as text, so it also places pages labelled "iv" or "A-3". Zotero sets it
// on every annotation; one without it cannot be placed among the others, so it
// goes last, by page number and then date added. Annotations with equal
// positions are ordered by date added.
func sortAnnotationsByPosition(anns []annotationSummary) {
	slices.SortStableFunc(anns, func(a, b annotationSummary) int {
		switch {
		case a.sortIndex != "" && b.sortIndex == "":
			return -1
		case a.sortIndex == "" && b.sortIndex != "":
			return 1
		case a.sortIndex != b.sortIndex:
			return strings.Compare(a.sortIndex, b.sortIndex)
		case a.sortIndex == "":
			if pa, pb := annotationPageNum(a.Page), annotationPageNum(b.Page); pa != pb {
				return pa - pb
			}
		}
		if a.DateAdded == b.DateAdded {
			return 0
		}
		ta, errA := parseZoteroTime(a.DateAdded)
		tb, errB := parseZoteroTime(b.DateAdded)
		switch {
		case errA == nil && errB == nil:
			return ta.Compare(tb)
		case errA == nil:
			return -1
		case errB == nil:
			return 1
		default:
			return strings.Compare(a.DateAdded, b.DateAdded)
		}
	})
}

// annotationExtent says how much of the matching annotations a capped read
// returned. Total is nil when the source does not report it.
type annotationExtent struct {
	Truncated bool
	Total     *int
}

func (e annotationExtent) meta() map[string]any {
	meta := map[string]any{"truncated": e.Truncated}
	if e.Total != nil {
		meta["total"] = *e.Total
	}
	return meta
}

// noteTruncatedAnnotations says on stderr that --limit cut an export.
func noteTruncatedAnnotations(cmd *cobra.Command, extent annotationExtent, count int) {
	if !extent.Truncated || commandQuiet(cmd) {
		return
	}
	of := ""
	if extent.Total != nil {
		of = fmt.Sprintf(" of %d", *extent.Total)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "note: --limit cut the export to %d%s annotations; use --limit 0 for all\n", count, of)
}

// libraryTotal counts the annotations of the whole library in the source that
// served the rows. It is only asked after a cut, and returns nil when that
// source gives no usable count: the rows are still a good answer.
func (r *annotationReader) libraryTotal(ctx context.Context, returned int) *int {
	params := map[string]string{"itemType": "annotation"}
	total := 0
	if r.provenance().Source == "local" {
		data, err := r.get(ctx, "items", "/items", params)
		if err != nil {
			return nil
		}
		var rows []json.RawMessage
		if json.Unmarshal(data, &rows) != nil {
			return nil
		}
		total = len(rows)
	} else {
		params["limit"] = "1"
		_, header, err := r.c.GetWithHeaderContext(ctx, "/items", params, "Total-Results")
		if err != nil {
			return nil
		}
		if total, err = strconv.Atoi(header); err != nil {
			return nil
		}
	}
	// A count that contradicts the cut (the library changed meanwhile, or the
	// header counts something else) is not reported.
	if total <= returned {
		return nil
	}
	return &total
}
