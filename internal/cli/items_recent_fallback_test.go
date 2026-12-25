// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/store"
)

// In auto mode a failure on a later page must serve the mirror as a whole, not
// splice mirror rows after the live ones and call the result live.
func TestFetchRecentItemsFallsBackToTheMirrorAsAWhole(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fastRetryBackoff(t)
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	at := func(age time.Duration) string { return now.Add(-age).Format(time.RFC3339) }
	mirror := recentItemsBody(t, []recentRow{
		{key: "MIRRORAA", itemType: "book", dateAdded: at(time.Hour)},
		{key: "MIRRORBB", itemType: "book", dateAdded: at(2 * time.Hour)},
		{key: "MIRRORCC", itemType: "note", dateAdded: at(3 * time.Hour)},
		{key: "MIRRORDD", itemType: "book", dateAdded: at(30 * 24 * time.Hour)},
	})
	var rows []json.RawMessage
	if err := json.Unmarshal([]byte(mirror), &rows); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", rows); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("items", "", len(rows)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	first := recentItemsBody(t, recentItemsRows("LIV", 100,
		func(int) string { return "book" },
		func(i int) time.Time { return now.Add(-time.Duration(i+1) * time.Second) }))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("start") != "0" {
			<-r.Context().Done() // times out
			return
		}
		_, _ = io.WriteString(w, first)
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL + "/users/0"}, 200*time.Millisecond, 0)
	c.NoCache = true

	// dryRun false, quiet true: no fallback note on stderr. The live page is
	// cached into the mirror only when the whole walk succeeds.
	data, prov, err := fetchRecentItems(context.Background(), c, &rootFlags{dataSource: "auto", quiet: true}, 0, 7, "book")
	if err != nil {
		t.Fatal(err)
	}
	if prov.Source != "local" {
		t.Errorf("source = %q, want local", prov.Source)
	}
	if got, want := recentItemsResultKeys(t, data), []string{"MIRRORAA", "MIRRORBB"}; !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}
