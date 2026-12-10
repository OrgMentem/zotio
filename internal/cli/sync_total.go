// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// errTotalResultsChanged marks a pass whose Total-Results moved between pages:
// the library changed under the walk, so its offsets no longer describe one
// snapshot. Tail restarts the walk on it; sync refuses the pass.
var errTotalResultsChanged = errors.New("Total-Results changed between pages")

// parseTotalResults reads a Zotero Total-Results header: the number of objects
// the whole query matches, independent of limit and start. present is false for
// an absent header, which is missing evidence rather than an error; err reports
// a header that is present but unusable (non-numeric or negative), which is
// evidence that the response cannot be trusted.
func parseTotalResults(header string) (total int, present bool, err error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false, nil
	}
	n, perr := strconv.Atoi(header)
	if perr != nil || n < 0 {
		return 0, true, fmt.Errorf("invalid Total-Results header %q", header)
	}
	return n, true, nil
}

// pageTotals judges the completeness of one paginated pass from the
// Total-Results header of each page.
//
// A short page is the pass's natural end only if the server's own count agrees.
// A faulty API or proxy can answer 200 with a well-formed but partial array;
// reading that as the end of the listing makes everything it omitted look
// deleted (full-pass sweep) or unchanged (version checkpoint). The count
// must agree with the offsets actually received, but a constant count
// does not prove that different pages came from the same snapshot:
//
//   - a malformed header is an error;
//   - the header is all-or-nothing across a pass, because a page that drops it
//     after others carried it is a different server answering;
//   - the total must not change between pages, because a moving total means the
//     pass is not one consistent snapshot and offsets may have shifted;
//   - a page must not run past the total;
//   - a pass that ends must end exactly at the total.
//
// A pass whose pages all lack the header proves nothing either way.
type pageTotals struct {
	total   int
	known   bool // at least one page carried a usable Total-Results
	missing bool // at least one page carried none
}

func isTagListing(path string) bool { return strings.HasSuffix(path, "/tags") }

func zeroTagTotal(header string) bool {
	total, present, err := parseTotalResults(header)
	return err == nil && present && total == 0
}

func tagIdentity(row json.RawMessage) (string, bool) {
	var obj map[string]any
	if json.Unmarshal(row, &obj) != nil {
		return "", false
	}
	name, _ := obj["tag"].(string)
	_, keyed := obj["key"]
	if name == "" || keyed {
		return "", false
	}
	if data, ok := obj["data"].(map[string]any); ok {
		if _, keyed := data["key"]; keyed {
			return "", false
		}
	}
	return extractID("tags", obj), true
}

func validateTagRows(rows []json.RawMessage, start int, seen map[string]json.RawMessage) error {
	for i, row := range rows {
		id, ok := tagIdentity(row)
		if !ok {
			return fmt.Errorf("invalid tag identity at offset %d: expected a non-empty tag string and no key", start+i)
		}
		if seen != nil {
			if _, exists := seen[id]; exists {
				return fmt.Errorf("duplicate tag identity at offset %d", start+i)
			}
			seen[id] = row
		}
	}
	return nil
}

// zeroTotalTagWalk verifies a tag listing that cannot use Total-Results.
// A short non-empty page is never terminal. Even a full page can be followed
// by an empty one. An empty first page needs a repeat at its starting offset.
type zeroTotalTagWalk struct {
	version      int
	seen         map[string]json.RawMessage
	observedPage bool
}

func (w *zeroTotalTagWalk) observe(header string, version, start, limit int, rows []json.RawMessage) (bool, error) {
	if !zeroTagTotal(header) {
		return false, fmt.Errorf("tag page at offset %d did not report the same zero Total-Results", start)
	}
	if version <= 0 || version != w.version {
		return false, fmt.Errorf("cannot verify tag listing at offset %d: Last-Modified-Version started at %d and this page reported %d (a stable positive version is required)", start, w.version, version)
	}
	if len(rows) > limit {
		return false, fmt.Errorf("tag page at offset %d returned %d objects, past the requested limit %d", start, len(rows), limit)
	}
	if err := validateTagRows(rows, start, w.seen); err != nil {
		return false, err
	}
	first := !w.observedPage
	w.observedPage = true
	if first && len(rows) == 0 {
		return false, nil
	}
	return len(rows) == 0, nil
}

// observe records one page that began at offset start and returned n objects.
func (p *pageTotals) observe(header string, start, n int) error {
	total, present, err := parseTotalResults(header)
	if err != nil {
		return err
	}
	if !present {
		if p.known {
			return fmt.Errorf("page at offset %d carries no Total-Results although earlier pages did", start)
		}
		p.missing = true
		return nil
	}
	if p.missing {
		return fmt.Errorf("page at offset %d carries Total-Results although earlier pages did not", start)
	}
	if p.known && total != p.total {
		return fmt.Errorf("%w at offset %d: from %d to %d", errTotalResultsChanged, start, p.total, total)
	}
	p.known, p.total = true, total
	if start+n > total {
		return fmt.Errorf("page at offset %d returned %d object(s), past Total-Results %d", start, n, total)
	}
	return nil
}

// finish checks a pass that ended naturally after receiving end objects.
func (p *pageTotals) finish(end int) error {
	if p.known && end != p.total {
		return fmt.Errorf("listing ended after %d object(s) but Total-Results is %d", end, p.total)
	}
	return nil
}

// verified reports whether every page of the pass carried a Total-Results
// header and all of them agreed with the objects received.
func (p *pageTotals) verified() bool { return p.known && !p.missing }
