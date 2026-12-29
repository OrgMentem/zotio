// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestListReadRefusesAVersionChangeWithoutACountChange(t *testing.T) {
	for _, format := range []string{"json", "ris"} {
		t.Run(format, func(t *testing.T) {
			keys := readaheadKeys(101)
			c, _ := nullTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				start := queryStart(r)
				w.Header().Set("Total-Results", "101")
				w.Header().Set("Last-Modified-Version", strconv.Itoa(start/100))
				if format == "ris" {
					fmt.Fprint(w, "TY  - BOOK\nER  - \n")
				} else {
					fmt.Fprint(w, readaheadRows(keys, start, 100))
				}
			})
			body, err := fetchLiveListPages(context.Background(), c, "/items", map[string]string{"format": format})
			if ExitCode(err) != 9 || !strings.Contains(err.Error(), "Last-Modified-Version") || len(body) != 0 {
				t.Fatalf("body = %s, error = %v; want no rows and exit 9", body, err)
			}
		})
	}
}

func TestListReadKeepsPagesWithoutAVersion(t *testing.T) {
	keys := readaheadKeys(101)
	for _, format := range []string{"json", "ris"} {
		t.Run(format, func(t *testing.T) {
			c, _ := nullTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				start := queryStart(r)
				w.Header().Set("Total-Results", "101")
				if start != 0 {
					w.Header().Del("Last-Modified-Version")
				}
				if format == "ris" {
					fmt.Fprintf(w, "TY  - BOOK\nID  - %s\nER  - \n", keys[start])
				} else {
					fmt.Fprint(w, readaheadRows(keys, start, 100))
				}
			})
			body, err := fetchLiveListPages(context.Background(), c, "/items", map[string]string{"format": format})
			if err != nil || !strings.Contains(string(body), keys[100]) {
				t.Fatalf("error = %v; want the last row despite the missing version header", err)
			}
		})
	}
}

func TestRenderedListRefusesMissingCSLItems(t *testing.T) {
	c, _ := nullTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Total-Results", "101")
		if queryStart(r) == 0 {
			fmt.Fprint(w, `{"items":[{"id":"first"}]}`)
			return
		}
		fmt.Fprint(w, `{"items":null}`)
	})
	body, err := fetchLiveListPages(context.Background(), c, "/items", map[string]string{"format": "csljson"})
	if ExitCode(err) != 5 || len(body) != 0 {
		t.Fatalf("body = %s, error = %v; want no partial CSL document and exit 5", body, err)
	}
}

func TestRenderedListValidatesSingleWebCSLPage(t *testing.T) {
	for _, limit := range []string{"0", "1"} {
		for _, document := range []string{`{"items":null}`, `{"items":[]}`, `[{"id":"A"}]`, `{"id":"A"}`} {
			c, _ := nullTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Total-Results", "1")
				fmt.Fprint(w, document)
			})
			body, err := fetchLiveListPages(context.Background(), c, "/items", map[string]string{"format": "csljson", "limit": limit})
			if document == `{"items":null}` {
				if ExitCode(err) != 5 || len(body) != 0 {
					t.Fatalf("limit %s: body=%s err=%v; want no document and exit 5", limit, body, err)
				}
			} else if err != nil || string(body) != document {
				t.Fatalf("limit %s: body=%s err=%v; want original %s", limit, body, err, document)
			}
		}
	}
}

func TestRenderedListKeepsEmptyWebCSLArrayAcrossPages(t *testing.T) {
	c, _ := nullTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Total-Results", "101")
		fmt.Fprint(w, `{"items":[]}`)
	})
	body, err := fetchLiveListPages(context.Background(), c, "/items", map[string]string{"format": "csljson"})
	var doc struct {
		Items []json.RawMessage `json:"items"`
	}
	if err != nil || json.Unmarshal(body, &doc) != nil || doc.Items == nil || len(doc.Items) != 0 {
		t.Fatalf("body=%s err=%v; want an empty CSL array", body, err)
	}
}

// The Web API returns 25 records of a rendered format by default and never more
// than 100, so "--limit 0 = no limit" must read every page or refuse.
func TestRenderedListReadsEveryWebPage(t *testing.T) {
	const total = 230
	handler := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.Atoi(q.Get("start"))
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil {
			limit = 25
		}
		w.Header().Set("Total-Results", strconv.Itoa(total))
		var rows []string
		for i := start; i < min(start+min(limit, 100), total); i++ {
			switch q.Get("format") {
			case "csljson":
				rows = append(rows, fmt.Sprintf(`{"id":"r%d"}`, i))
			case "bibtex":
				// Keys are unique within one response only.
				rows = append(rows, fmt.Sprintf("@book{key%d,\n\ttitle = {T%d},\n}", i-start, i))
			default:
				rows = append(rows, fmt.Sprintf("TY  - BOOK\nID  - r%d\nER  - ", i))
			}
		}
		if q.Get("format") == "csljson" {
			_, _ = w.Write([]byte(`{"items":[` + strings.Join(rows, ",") + `]}`))
			return
		}
		_, _ = w.Write([]byte(strings.Join(rows, "\n\n")))
	}
	read := func(t *testing.T, params map[string]string) (string, int64, error) {
		t.Helper()
		c, requests := nullTestClient(t, handler)
		data, err := fetchLiveListPages(context.Background(), c, "/items", params)
		return string(data), requests.Load(), err
	}

	for _, tc := range []struct {
		name            string
		params          map[string]string
		first, last     int
		records, awaits int
	}{
		{"no limit", map[string]string{"format": "ris"}, 0, 229, 230, 3},
		{"no limit from a start", map[string]string{"format": "ris", "start": "150"}, 150, 229, 80, 1},
		{"large limit with a start", map[string]string{"format": "ris", "start": "10", "limit": strconv.Itoa(math.MaxInt)}, 10, 229, 220, 3},
		{"limit above one page", map[string]string{"format": "ris", "limit": "120"}, 0, 119, 120, 2},
		{"one page", map[string]string{"format": "ris", "limit": "30"}, 0, 29, 30, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, requests, err := read(t, tc.params)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(body, "TY  - "); got != tc.records {
				t.Errorf("got %d records, want %d", got, tc.records)
			}
			for _, i := range []int{tc.first, tc.last} {
				if !strings.Contains(body, fmt.Sprintf("ID  - r%d\n", i)) {
					t.Errorf("record r%d is missing", i)
				}
			}
			if requests != int64(tc.awaits) {
				t.Errorf("sent %d requests, want %d", requests, tc.awaits)
			}
		})
	}

	t.Run("csljson stays one document", func(t *testing.T) {
		body, _, err := read(t, map[string]string{"format": "csljson"})
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Items []struct{ ID string } `json:"items"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Items) != total || doc.Items[total-1].ID != "r229" {
			t.Errorf("got %d items, want %d in order", len(doc.Items), total)
		}
	})

	t.Run("bibtex keys stay unique across pages", func(t *testing.T) {
		body, _, err := read(t, map[string]string{"format": "bibtex"})
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, line := range strings.Split(body, "\n") {
			if key, ok := strings.CutPrefix(line, "@book{"); ok {
				if seen[key] {
					t.Errorf("citation key %q is repeated", key)
				}
				seen[key] = true
			}
		}
		if len(seen) != total {
			t.Errorf("got %d entries, want %d", len(seen), total)
		}
	})

	t.Run("bib ignores paging, so it stays one request", func(t *testing.T) {
		_, requests, err := read(t, map[string]string{"format": "bib"})
		if err != nil || requests != 1 {
			t.Errorf("sent %d requests, error %v; want one request and its answer", requests, err)
		}
	})

	t.Run("a single-document format is refused, not cut off", func(t *testing.T) {
		body, _, err := read(t, map[string]string{"format": "atom"})
		if err == nil {
			t.Fatalf("got %d bytes and no error, want a refusal", len(body))
		}
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "230 match") {
			t.Errorf("error = %v (exit %d), want a usage error that names the count", err, ExitCode(err))
		}
	})
}
