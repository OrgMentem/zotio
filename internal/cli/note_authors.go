// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

const (
	// maxNoteAuthors bounds the authors property of a note: a paper from a
	// large collaboration can name thousands.
	maxNoteAuthors = 50
	// noteAuthorsMore is the last entry of a cut list. It is not a name, so it
	// is never rendered as a wikilink.
	noteAuthorsMore = "et al."
)

// leadingAuthors keeps the first three names for item citations and bundle
// annotations, whose output does not follow the longer list notes carry.
func leadingAuthors(authors []string) []string {
	return authors[:min(len(authors), 3)]
}
