// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

func TestPermanentDeleteReapsMirroredFulltext(t *testing.T) {
	const (
		attachment = "ATTACH01"
		parent     = "PARENT01"
		items      = `[{"key":"PARENT01","version":1,"data":{"itemType":"book","title":"Parent"}},{"key":"ATTACH01","version":1,"data":{"itemType":"attachment","parentItem":"PARENT01","contentType":"application/pdf"}}]`
		payload    = `{"content":"erasable document text"}`
	)

	for _, tc := range []struct {
		name        string
		deleteKey   string
		duringFetch bool
	}{
		{"direct delete before sync", attachment, false},
		{"parent delete during fetch", parent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
			db, err := store.OpenWithContext(ctx, helpersTestDefaultDBPath(t, "zotio"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			c := syncTestClient("http://zotero.test")
			serve := func(onAttachmentFetch func() error) {
				c.HTTPClient.Transport = externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					header := make(http.Header)
					header.Set("Last-Modified-Version", "3")
					var body string
					switch req.URL.Path {
					case "/items":
						header.Set("Total-Results", "2")
						body = items
					case "/fulltext":
						body = `{"ATTACH01":3}`
					case "/items/ATTACH01/fulltext":
						if onAttachmentFetch != nil {
							if err := onAttachmentFetch(); err != nil {
								return nil, err
							}
						}
						body = payload
					default:
						return nil, fmt.Errorf("unexpected request: %s", req.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
			}
			serve(nil)
			if res := syncResource(ctx, c, db, "items", 0, true, 0, false); res.Err != nil {
				t.Fatalf("sync items: %v", res.Err)
			}
			if err := syncFulltext(ctx, c, db, true); err != nil {
				t.Fatalf("sync fulltext: %v", err)
			}
			if got, ok, err := localPDFFulltext(ctx, db, parent); err != nil || !ok || string(got) != payload {
				t.Fatalf("parent fulltext before delete = %s, %t, %v", got, ok, err)
			}
			version, err := db.Get("fulltext-versions", attachment)
			if err != nil {
				t.Fatal(err)
			}
			var ftsID int64
			if err := db.QueryRowContext(ctx, `SELECT rowid FROM resources_fts WHERE resource_type = 'fulltext' AND id = ?`, attachment).Scan(&ftsID); err != nil {
				t.Fatal(err)
			}

			assertGone := func() {
				t.Helper()
				cmd := newItemsFulltextCmd(&rootFlags{dataSource: "local"})
				cmd.SetArgs([]string{attachment})
				cmd.SetOut(io.Discard)
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				if err := cmd.ExecuteContext(ctx); ExitCode(err) != 3 {
					t.Fatalf("local fulltext: got %v, want not found", err)
				}
				for _, resource := range []string{"items", "fulltext", "fulltext-versions"} {
					if raw, err := db.Get(resource, attachment); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("%s after delete = %s, %v; want not found", resource, raw, err)
					}
				}
				var docs int
				err := db.QueryRowContext(ctx, `SELECT count(*) FROM resources_fts WHERE resource_type = 'fulltext' AND id = ?`, attachment).Scan(&docs)
				if err != nil || docs != 0 {
					t.Fatalf("fulltext FTS entries after delete = %d, %v; want none", docs, err)
				}
			}

			if tc.duringFetch {
				// The fetch started before any deletion check could exclude the key.
				serve(func() error { return db.ReapMirroredItem(tc.deleteKey) })
				if err := syncFulltext(ctx, c, db, true); err != nil {
					t.Fatalf("sync with in-flight delete: %v", err)
				}
			} else if err := db.ReapMirroredItem(tc.deleteKey); err != nil {
				t.Fatal(err)
			}
			assertGone()

			serve(func() error { return errors.New("requested a deleted attachment from the stale index") })
			if err := syncFulltext(ctx, c, db, true); err != nil {
				t.Fatalf("sync against stale index: %v", err)
			}
			assertGone()

			// Simulate a mirror written by a binary that left the document behind.
			if _, err := db.ExecWrite(ctx, `INSERT INTO resources (resource_type, id, data)
				VALUES ('fulltext', ?, ?), ('fulltext-versions', ?, ?)`, attachment, payload, attachment, string(version)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecWrite(ctx, `INSERT INTO resources_fts (rowid, id, resource_type, content)
				VALUES (?, ?, 'fulltext', ?)`, ftsID, attachment, payload); err != nil {
				t.Fatal(err)
			}
			if got, ok, err := localPDFFulltext(ctx, db, attachment); err != nil || ok {
				t.Fatalf("fulltext left by an old mirror = %s, %t, %v; want not found", got, ok, err)
			}

			for _, resource := range []string{"items", "items-trash"} {
				if _, err := db.SweepMissingContext(ctx, resource, nil); err != nil {
					t.Fatal(err)
				}
				if marked, err := db.PendingDeletion(resource, attachment); err != nil || marked {
					t.Fatalf("%s attachment marker = %t, %v; the sweep must retire it", resource, marked, err)
				}
			}
			assertGone()
		})
	}
}

func TestAutoReadPublicationPreservesConfirmedMirrorEdit(t *testing.T) {
	const (
		key        = "ABCD2345"
		path       = "/items/" + key
		oldTitle   = "laggingtitle"
		newTitle   = "confirmedtitle"
		oldItem    = `{"key":"ABCD2345","version":1,"data":{"itemType":"book","title":"laggingtitle"}}`
		freshItem  = `{"key":"ABCD2345","version":2,"data":{"itemType":"book","title":"confirmedtitle"}}`
		staleTrash = `[{"key":"ABCD2345","version":1,"data":{"itemType":"book","title":"laggingtitle","deleted":1}}]`
	)
	ctx := t.Context()
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	seedWriteThroughItem(t, key, oldItem)
	auto := &rootFlags{dataSource: "auto"}
	local := &rootFlags{dataSource: "local"}

	// Keep the pre-edit response and publish it only after the real
	// write-through has committed the edited item and marker.
	got, prov, err := resolveReadViaClient(ctx, nil, auto, "items", false, path, nil, func() (json.RawMessage, error) {
		snapshot := json.RawMessage(oldItem)
		applyMirrorWriteThrough(&mutation.Envelope{
			Plan: mutation.Plan{Operations: []mutation.Op{{
				ID: "update", Key: key, Kind: "item_update",
				Changes: []mutation.Change{{Field: "title", Add: newTitle}},
			}}},
			Result: &mutation.Result{
				Summary: mutation.ResultSummary{Applied: 1},
				Items:   []mutation.ResultItem{{OpID: "update", Key: key, Status: "applied"}},
			},
		})
		return snapshot, nil
	})
	if err != nil || prov.Source != "live" || jsonStringField(got, "title") != oldTitle {
		t.Fatalf("auto read = %s, %s, %v; want the original live response", got, prov.Source, err)
	}

	db, err := openStoreForRead(ctx, "zotio")
	if err != nil || db == nil {
		t.Fatalf("open mirror: %v", err)
	}
	defer db.Close()
	assertEdit := func() {
		t.Helper()
		got, _, err := resolveReadViaClient(ctx, nil, local, "items", false, path, nil, nil)
		if err != nil || jsonStringField(got, "title") != newTitle {
			t.Fatalf("local get = %s, %v; want title %s", got, err, newTitle)
		}
		if hits, err := db.SearchContext(ctx, newTitle, 10); err != nil || len(hits) != 1 || jsonStringField(hits[0], "key") != key {
			t.Fatalf("search for the confirmed title = %s, %v; want the edited item", hits, err)
		}
		if hits, err := db.SearchContext(ctx, oldTitle, 10); err != nil || len(hits) != 0 {
			t.Fatalf("search for the old title = %s, %v; want no hits", hits, err)
		}
	}
	assertEdit()

	// A read of the opposite lifecycle resource cannot erase the live edit.
	if _, _, err := resolveReadViaClient(ctx, nil, auto, "items-trash", true, "/items/trash", nil, func() (json.RawMessage, error) {
		return json.RawMessage(staleTrash), nil
	}); err != nil {
		t.Fatal(err)
	}
	assertEdit()

	// Matching the pending edit on an ordinary read is not confirmation.
	if _, _, err := resolveReadViaClient(ctx, nil, auto, "items", false, path, nil, func() (json.RawMessage, error) {
		return json.RawMessage(freshItem), nil
	}); err != nil {
		t.Fatal(err)
	}
	if markers, err := db.PendingWrites("items"); err != nil || len(markers[key].Changes) == 0 || markers[key].Deleted {
		t.Fatalf("pending field changes after a fresh read = %v, %v; want the edit marker", markers, err)
	}
}
