// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// An item that stops matching between two pages moves every later row up by
// one, so a row that still matches falls between the pages. materialize --prune
// would take it out of the collection.
func TestSearchItemsWalkRestartsWhenTheResultMoves(t *testing.T) {
	var mu sync.Mutex
	var all []string
	for i := range 150 {
		all = append(all, fmt.Sprintf("K%03d", i))
	}
	serve := func(moves int) http.HandlerFunc {
		version := 0 // Zotero 10 starts here, before the first local change.
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			if start > 0 && moves > 0 {
				moves--
				version++
				// One leaves and one joins: the total alone proves nothing.
				all = append(all[1:], fmt.Sprintf("N%03d", version))
			}
			var rows []string
			for _, key := range all[start:min(start+100, len(all))] {
				rows = append(rows, `{"key":"`+key+`","data":{}}`)
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(all)))
			w.Header().Set("Last-Modified-Version", strconv.Itoa(version))
			_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
		}
	}
	c, _ := nullTestClient(t, serve(1))
	items, err := searchesMaterializeItems(context.Background(), c, "/searches/S/items", "saved search S")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.Key)
	}
	mu.Lock()
	want := slices.Clone(all)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Errorf("got %d keys (K100 present: %v), want the %d current members", len(got), slices.Contains(got, "K100"), len(want))
	}

	c, _ = nullTestClient(t, serve(100))
	_, err = searchesMaterializeItems(context.Background(), c, "/searches/S/items", "saved search S")
	if !errors.Is(err, errSearchResultChanged) || ExitCode(err) != 9 {
		t.Errorf("a result that never settles: error = %v (exit %d), want a refusal with exit 9", err, ExitCode(err))
	}
}
