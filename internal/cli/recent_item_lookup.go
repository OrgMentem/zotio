// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Resolve an item zotio just created, when the write path could not report its key.

package cli

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"zotio/internal/client"
)

// How far back through recently added top-level items a single lookup goes, and
// the page size where a batch reads its whole time window (recentTopItemsSince).
const recentItemLookupLimit = 50

// Slack subtracted from the pre-write wall clock before comparing against
// Zotero's dateAdded. Both processes share this machine's clock, so this only
// absorbs the API's second-level granularity.
const recentItemClockSkew = 2 * time.Minute

// findRecentlyAddedItemKey resolves the key of an item created after floor that
// matches title and itemType and is not in prior (the keys seen before the
// write), returning "" unless the match is unambiguous.
//
// Used where a write succeeded but its own response could not name the key:
// Zotero's connector reports only a title for a recognised PDF, and can return
// HTTP 500 having already created the item. Matching is anchored to a wall-clock
// floor captured before the write, because a title alone can land on an older
// item that merely shares it — the connector writes into whatever library the
// desktop pane targets, which need not be the library zotio reads.
//
// Returns the key and how many recently added items matched the title, so a
// caller can distinguish "not there" from "ambiguous" and refuse to guess.
func findRecentlyAddedItemKey(c *client.Client, title, itemType string, floor time.Time, prior map[string]bool) (key string, matched int, err error) {
	keys, err := findRecentlyAddedItemKeys(c, title, itemType, floor)
	if err != nil {
		return "", 0, err
	}
	keys = slices.DeleteFunc(keys, func(key string) bool { return prior[key] })
	if len(keys) != 1 {
		return "", len(keys), nil
	}
	return keys[0], 1, nil
}

// findRecentlyAddedItemKeys returns every recent title/type match. Callers that
// hold stronger per-write evidence, such as the stored file's MD5, can use the
// full set without guessing from title alone.
func findRecentlyAddedItemKeys(c *client.Client, title, itemType string, floor time.Time) ([]string, error) {
	if strings.TrimSpace(title) == "" || itemType == "" {
		return nil, nil
	}
	// The item was created seconds ago; a cached list would not contain it.
	c.NoCache = true
	data, err := c.Get("/items/top", map[string]string{
		"sort":      "dateAdded",
		"direction": "desc",
		"limit":     strconv.Itoa(recentItemLookupLimit),
	})
	if err != nil {
		return nil, err
	}
	var top []json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(top))
	for _, entry := range top {
		if !strings.EqualFold(storedFieldText(jsonStringField(entry, "title")), storedFieldText(title)) {
			continue
		}
		if jsonStringField(entry, "itemType") != itemType {
			continue
		}
		if !addedAfter(entry, floor) {
			continue
		}
		keys = append(keys, jsonStringField(entry, "key"))
	}
	return keys, nil
}

var lineBreaks = regexp.MustCompile(`[\r\n]+`)

// storedFieldText is value as Zotero stores a one-line field: composed Unicode
// (NFC), no surrounding space, and a space for each run of line breaks. A title
// from a PDF or a macOS file name often comes in decomposed form, and a
// read-back that compares it as sent never finds the item.
func storedFieldText(value string) string {
	return strings.TrimSpace(lineBreaks.ReplaceAllString(norm.NFC.String(value), " "))
}
