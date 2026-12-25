// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

// The reading queue was the one table of this family that already sanitized,
// so it was also the one whose remaining hole was easy to miss:
// sanitizeForTerminal keeps tabs by design (helpers.go), and every cell here
// is fed to newTabWriter, where a tab inside a cell opens a column and pushes
// the author, year and date under the wrong headers. The key was not folded at
// all. Both halves are stored text, so both go through advisoryCell now.
func TestPrintReadingListRendersHostileLibraryTextAsInertData(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	result := readingListResult{
		Count:  2,
		Oldest: "2026-07-09\n== FAKE HEADING ==\x1b[31m",
		Items: []readingListItem{
			{Key: "K1", Title: "Plain Title", Author: "Jane Smith", Year: "2026", DateAdded: "2026-07-09", ItemType: "journalArticle"},
			{Key: "K2\x1b[32m", Title: hostileLibraryText, Author: "Ada\tLovelace", Year: "2026\n", DateAdded: "2026-07-10", ItemType: "book\tfake"},
		},
	}
	if err := printReadingList(cmd, result); err != nil {
		t.Fatalf("printReadingList: %v", err)
	}
	body := out.String()
	assertNoTerminalInjection(t, "reading list", body)
	assertOneRowPerRecord(t, "reading list", body, "Key", 2)
	if !strings.Contains(body, "Reading queue: 2 items") {
		t.Fatalf("the header line is gone:\n%q", body)
	}
}

// The title column used to be truncated at 80, a width inherited from the CLI
// this command was imported from and never justified anywhere. Folding tabs
// here means going through advisoryCell, which carries the cell budget with
// it, so the column now matches printTable and every other ranked item list.
// This pins that decision: a title too wide for the shared budget is cut.
func TestPrintReadingListTruncatesTheTitleToTheSharedCellBudget(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	long := strings.Repeat("x", advisoryCellWidth+12)
	if err := printReadingList(cmd, readingListResult{
		Count:  1,
		Oldest: "2026-07-09",
		Items:  []readingListItem{{Key: "K1", Title: long, Author: "Jane Smith", Year: "2026", DateAdded: "2026-07-09", ItemType: "book"}},
	}); err != nil {
		t.Fatalf("printReadingList: %v", err)
	}
	body := out.String()
	if strings.Contains(body, long) {
		t.Fatalf("the title prints whole, so this table still carries a wider budget than every other one:\n%q", body)
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, "x") {
			continue
		}
		for _, cell := range tabwriterColumnGap.Split(strings.TrimRight(line, " "), -1) {
			if strings.HasPrefix(cell, "x") && displayWidth(cell) > advisoryCellWidth {
				t.Fatalf("the title cell is %d columns wide, want at most %d:\n%q", displayWidth(cell), advisoryCellWidth, body)
			}
		}
	}
}

// --limit 0 means the whole queue; Zotero serves at most 100 rows per request.
func TestReadingListLimitZeroReadsEveryPage(t *testing.T) {
	const total = 130
	rows := make([]string, 0, total)
	for i := range total {
		key := fmt.Sprintf("ITM%03d", i)
		rows = append(rows, `{"key":"`+key+`","data":{"key":"`+key+`","itemType":"journalArticle","dateAdded":"2026-01-01T00:00:00Z"}}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/users/0/items" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 25
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		from := min(start, total)
		_, _ = w.Write([]byte("[" + strings.Join(rows[from:min(from+min(limit, 100), total)], ",") + "]"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	for _, limit := range []int{0, 120} {
		cmd := newReadingListCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--limit", strconv.Itoa(limit)})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("reading-list --limit %d: %v", limit, err)
		}
		want := limit
		if want == 0 {
			want = total
		}
		if env := decodeResultsArrayEnvelope(t, out.Bytes()); len(env.Results) != want {
			t.Fatalf("--limit %d: got %d items, want %d", limit, len(env.Results), want)
		}
	}
}

// A queue tag or tag scope that starts with a hyphen names that tag; Zotero's
// tag filter would otherwise select every item that does NOT carry it.
func TestTagFiltersMatchHyphenTagLiterally(t *testing.T) {
	var mu sync.Mutex
	var tags []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if tag := r.URL.Query().Get("tag"); tag != "" {
			mu.Lock()
			tags = append(tags, tag)
			mu.Unlock()
		}
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := func() *rootFlags { return &rootFlags{asJSON: true, dataSource: "live", noCache: true} }

	for _, run := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{newReadingListCmd(flags()), []string{"--tag=-draft"}},
		{newAnnotationsExportCmd(flags()), []string{"--scope", "tag:-draft"}},
	} {
		run.cmd.SetOut(&bytes.Buffer{})
		run.cmd.SetErr(&bytes.Buffer{})
		run.cmd.SetArgs(run.args)
		if err := run.cmd.Execute(); err != nil {
			t.Fatalf("%s %v: %v", run.cmd.Name(), run.args, err)
		}
	}
	if !slices.Equal(tags, []string{`\-draft`, `\-draft`}) {
		t.Fatalf("tag filters = %q, want the escaped literal tag twice", tags)
	}

	// The desktop API and the mirror split on "||" with or without spaces.
	for _, tag := range []string{"a || b", "a||b"} {
		cmd := newReadingListCmd(flags())
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"--tag", tag})
		if err := cmd.Execute(); ExitCode(err) != 2 {
			t.Fatalf("--tag %q: err = %v, want usage error (exit 2)", tag, err)
		}
	}
}
