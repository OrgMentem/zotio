// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// What the mirror keeps and drops when objects are erased on a plane that has
// no deletion feed. The fake's feed stays empty, as the desktop's does.

package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"zotio/internal/store"
)

func erasedTestSync(t *testing.T, baseURL, dbPath string, args ...string) {
	t.Helper()
	args = append([]string{"--resources", deletedFeedResources}, args...)
	if _, err := runDeletedFeedSync(t, baseURL, dbPath, args...); err != nil {
		t.Fatalf("sync %v: %v", args, err)
	}
}

func erasedTestOpen(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func erasedTestHasFulltext(t *testing.T, db *store.Store, key string) bool {
	t.Helper()
	_, ok, err := db.Fulltext(key)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A full sync removes the text of an erased attachment, including text an
// earlier sweep left behind without its item row.
func TestSyncFullRemovesErasedFulltext(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, srv.URL+"/users/0", dbPath)

	const leftover = "GONE2345"
	db := erasedTestOpen(t, dbPath)
	if _, err := db.UpsertFulltextContext(context.Background(), []string{leftover},
		[]json.RawMessage{json.RawMessage(`{"content":"leftover"}`)}, "test", map[string]int{leftover: 3}); err != nil {
		t.Fatal(err)
	}

	fake.set("items", deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	erasedTestSync(t, srv.URL+"/users/0", dbPath, "--full")

	for _, key := range []string{deletedFeedChildKey, leftover} {
		if erasedTestHasFulltext(t, db, key) {
			t.Errorf("full text of erased %s is still stored", key)
		}
	}
}

// With one worker the items sweep runs before the trash pass has stored the
// row, so the sweep alone cannot tell a trashed attachment from an erased one.
func TestSyncFullKeepsFulltextOfNewlyTrashedAttachment(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, srv.URL+"/users/0", dbPath)

	fake.set("items",
		deletedFeedItem(deletedFeedItemKey, 9, `"itemType":"book","title":"Ghost zebra item"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash", deletedFeedItem(deletedFeedChildKey, 11,
		`"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","deleted":1`))
	erasedTestSync(t, srv.URL+"/users/0", dbPath, "--full", "--concurrency", "1")

	if !erasedTestHasFulltext(t, erasedTestOpen(t, dbPath), deletedFeedChildKey) {
		t.Errorf("full text of a trashed attachment was removed; it must survive a restore")
	}
}
