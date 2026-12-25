// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"slices"
	"strings"
)

// duplicateResolveExcerptWidth bounds a quoted value to about one terminal line.
const duplicateResolveExcerptWidth = 120

// duplicateResolveDifferingFieldNotes names the duplicate's values that go to
// the trash because the kept item already has a different one. It covers only
// fields a person writes: dates, access dates and similar imported fields
// differ on most DOI duplicates and would bury the plan.
func duplicateResolveDifferingFieldNotes(kept, dup duplicateResolveItem) []string {
	var notes []string
	for _, field := range []string{"title", "shortTitle", "abstractNote"} {
		before, value := stringFromMap(kept.Data, field), stringFromMap(dup.Data, field)
		if before == "" {
			continue // The merge fills it, or notes that the item types differ.
		}
		keptWords, dupWords := strings.Fields(before), strings.Fields(value)
		if len(dupWords) > 0 && !slices.Equal(keptWords, dupWords) {
			notes = append(notes, fmt.Sprintf("Keep %s; the duplicate has: %s", field, duplicateResolveExcerpt(keptWords, dupWords)))
		}
	}
	if before := stringFromMap(kept.Data, "extra"); before != "" {
		// Extra is a list of lines, so quote only the lines that would be lost.
		// The citation key has its own note.
		seen := map[string]bool{"": true}
		for line := range strings.SplitSeq(before, "\n") {
			seen[strings.Join(strings.Fields(line), " ")] = true
		}
		var lost []string
		for line := range strings.SplitSeq(duplicateResolveExtraWithoutCiteKey(stringFromMap(dup.Data, "extra")), "\n") {
			line = strings.Join(strings.Fields(line), " ")
			if !seen[line] {
				seen[line] = true
				lost = append(lost, line)
			}
		}
		if len(lost) > 0 {
			notes = append(notes, "Keep extra; the duplicate also has: "+truncate(strings.Join(lost, "; "), duplicateResolveExcerptWidth))
		}
	}
	return notes
}

// duplicateResolveExcerpt shortens the duplicate's value. A long value that
// starts like the kept one is quoted from just before the first difference, so
// the excerpt does not show only text that both items share.
func duplicateResolveExcerpt(kept, dup []string) string {
	text := strings.Join(dup, " ")
	if displayWidth(text) <= duplicateResolveExcerptWidth {
		return text
	}
	same := 0
	for same < len(kept) && same < len(dup) && kept[same] == dup[same] {
		same++
	}
	const context = 3
	if same > context && same < len(dup) {
		text = "..." + strings.Join(dup[same-context:], " ")
	}
	return truncate(text, duplicateResolveExcerptWidth)
}
