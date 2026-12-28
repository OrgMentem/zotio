// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/store"
)

func TestSyncFulltext_StoresAndIndexes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		if since := r.URL.Query().Get("since"); since != "0" {
			t.Errorf("/fulltext since=%q, want 0", since)
		}
		w.Header().Set("Last-Modified-Version", "3")
		_, _ = io.WriteString(w, `{"ATT1":3}`)
	})
	mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"content":"hello world","indexedChars":11,"totalChars":11}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	// full=true -> cursor 0, since=0 always sent.
	if err := syncFulltext(context.Background(), c, db, true); err != nil {
		t.Fatalf("syncFulltext: %v", err)
	}

	data, ok, err := db.Fulltext("ATT1")
	if err != nil {
		t.Fatalf("Fulltext: %v", err)
	}
	if !ok {
		t.Fatal("Fulltext(ATT1) not stored")
	}
	if len(data) == 0 {
		t.Fatal("Fulltext(ATT1) empty")
	}

	// The stored full text is FTS-indexed via the shared resources_fts path.
	hits, err := db.Search("hello", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) == 0 {
		t.Error("Search(hello) found no full-text rows")
	}

	if v, _, _ := db.StoredLibraryVersionContext(context.Background(), "fulltext"); v != 3 {
		t.Errorf("fulltext cursor = %d, want 3", v)
	}
}

type cancelOnEOFReadCloser struct {
	io.ReadCloser
	cancel   func()
	canceled atomic.Bool
}

func (b *cancelOnEOFReadCloser) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF && b.canceled.CompareAndSwap(false, true) {
		b.cancel()
	}
	return n, err
}

func TestSyncFulltext_CanceledContextsStopIndexAndPerItemFanout(t *testing.T) {
	var indexRequests atomic.Int64
	var perItemRequests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		indexRequests.Add(1)
		w.Header().Set("Last-Modified-Version", "9")
		_, _ = io.WriteString(w, `{"ATT1":3,"ATT2":4}`)
	})
	mux.HandleFunc("/items/", func(w http.ResponseWriter, r *http.Request) {
		perItemRequests.Add(1)
		_, _ = io.WriteString(w, `{"content":"unexpected"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	preCanceledCtx, cancelPreCanceled := context.WithCancel(context.Background())
	cancelPreCanceled()
	if err := syncFulltext(preCanceledCtx, c, db, true); err == nil {
		t.Fatal("syncFulltext with pre-canceled context succeeded, want error")
	}
	if got := indexRequests.Load(); got != 0 {
		t.Fatalf("/fulltext index requests with pre-canceled context = %d, want 0", got)
	}
	if got := perItemRequests.Load(); got != 0 {
		t.Fatalf("per-item fulltext requests with pre-canceled context = %d, want 0", got)
	}

	fanoutCtx, cancelFanout := context.WithCancel(context.Background())
	defer cancelFanout()
	c.HTTPClient = &http.Client{Transport: externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err == nil && req.URL.Path == "/fulltext" {
			resp.Body = &cancelOnEOFReadCloser{ReadCloser: resp.Body, cancel: cancelFanout}
		}
		return resp, err
	})}
	if err := syncFulltext(fanoutCtx, c, db, true); err == nil {
		t.Fatal("syncFulltext with post-index cancellation succeeded, want error")
	}
	if got := indexRequests.Load(); got != 1 {
		t.Fatalf("/fulltext index requests = %d, want 1 before cancellation", got)
	}
	if got := perItemRequests.Load(); got != 0 {
		t.Fatalf("per-item fulltext requests = %d, want 0 after pre-fanout cancellation", got)
	}
}

func TestSyncFulltext_FetchFailureRetainsCheckpointAndSuccessfulRows(t *testing.T) {
	fastRetryBackoff(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		if since := r.URL.Query().Get("since"); since != "4" {
			t.Errorf("/fulltext since=%q, want 4", since)
		}
		w.Header().Set("Last-Modified-Version", "9")
		_, _ = io.WriteString(w, `{"ATTOK":9,"ATTFAIL":9}`)
	})
	mux.HandleFunc("/items/ATTOK/fulltext", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"content":"stored despite peer failure"}`)
	})
	mux.HandleFunc("/items/ATTFAIL/fulltext", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporary failure", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if err := db.SaveLibraryVersion("fulltext", c.Plane(), 4); err != nil {
		t.Fatalf("seed fulltext checkpoint: %v", err)
	}

	if err := syncFulltext(context.Background(), c, db, false); err == nil {
		t.Fatal("syncFulltext succeeded despite attachment fetch failure")
	}
	if got, err := db.GetLibraryVersion("fulltext", c.Plane()); err != nil || got != 4 {
		t.Fatalf("fulltext checkpoint = %d, %v; want unchanged 4", got, err)
	}
	data, ok, err := db.Fulltext("ATTOK")
	if err != nil || !ok || len(data) == 0 {
		t.Fatalf("successful ATTOK row = %q, %t, %v; want stored row", data, ok, err)
	}
}

func TestSyncFulltext_PersistenceFailureRetainsCheckpoint(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "9")
		_, _ = io.WriteString(w, `{"ATT1":9}`)
	})
	mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"content":"cannot persist"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	dbPath := filepath.Join(t.TempDir(), "data.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if err := db.SaveLibraryVersion("fulltext", c.Plane(), 4); err != nil {
		t.Fatalf("seed fulltext checkpoint: %v", err)
	}
	triggerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open trigger connection: %v", err)
	}
	defer triggerDB.Close()
	if _, err := triggerDB.Exec(`
		CREATE TRIGGER reject_fulltext
		BEFORE INSERT ON resources
		WHEN NEW.resource_type = 'fulltext'
		BEGIN
			SELECT RAISE(ABORT, 'reject fulltext');
		END`); err != nil {
		t.Fatalf("create fulltext rejection trigger: %v", err)
	}

	if err := syncFulltext(context.Background(), c, db, false); err == nil {
		t.Fatal("syncFulltext succeeded despite persistence failure")
	}
	if got, err := db.GetLibraryVersion("fulltext", c.Plane()); err != nil || got != 4 {
		t.Fatalf("fulltext checkpoint = %d, %v; want unchanged 4", got, err)
	}
}

// A 200 whose body is JSON null is not an empty change index (that is {}).
// null decodes into a nil map without error, so the pass used to run no
// fetches, save the response's version, and skip the changed attachment on
// every later pass.
func TestSyncFulltextNullIndexRetainsCheckpoint(t *testing.T) {
	var indexCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		if since := r.URL.Query().Get("since"); since != "4" {
			t.Errorf("/fulltext since=%q, want 4", since)
		}
		w.Header().Set("Last-Modified-Version", "9")
		if indexCalls.Add(1) == 1 {
			_, _ = io.WriteString(w, `null`)
			return
		}
		_, _ = io.WriteString(w, `{"ATT1":9}`)
	})
	mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"content":"recovered text","indexedChars":14,"totalChars":14}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if err := db.SaveLibraryVersionContext(context.Background(), "fulltext", c.BaseURL, 4); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}

	if err := syncFulltext(context.Background(), c, db, false); err == nil {
		t.Fatal("syncFulltext accepted a null index, want an error")
	}
	if v, _, _ := db.StoredLibraryVersionContext(context.Background(), "fulltext"); v != 4 {
		t.Fatalf("fulltext checkpoint after a null index = %d, want 4 (unchanged)", v)
	}

	if err := syncFulltext(context.Background(), c, db, false); err != nil {
		t.Fatalf("syncFulltext after the plane recovered: %v", err)
	}
	if _, ok, err := db.Fulltext("ATT1"); err != nil || !ok {
		t.Fatalf("Fulltext(ATT1) = ok %v, err %v; want the recovered document stored", ok, err)
	}
	if v, _, _ := db.StoredLibraryVersionContext(context.Background(), "fulltext"); v != 9 {
		t.Errorf("fulltext checkpoint after recovery = %d, want 9", v)
	}
}

// Zotero stores version 0 for text it indexed locally, so a reindexed document
// is listed at 0 again, or drops from a synced version to 0. A restored
// library lists a lower version. Each must be fetched again.
func TestSyncFulltextRefetchesUnidentifiedOrRevertedVersions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int
	}{
		{name: "local reindex", before: 0, after: 0},
		{name: "synced document reindexed", before: 7, after: 0},
		{name: "restored lower version", before: 7, after: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var version atomic.Int64
			var content atomic.Value
			mux := http.NewServeMux()
			mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"ATT1":%d}`, version.Load())
			})
			mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"content":%q}`, content.Load())
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
			c.NoCache = true
			db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			defer db.Close()
			for _, pass := range []struct {
				version int
				content string
			}{{tc.before, "old text"}, {tc.after, "new text"}} {
				version.Store(int64(pass.version))
				content.Store(pass.content)
				if err := syncFulltext(context.Background(), c, db, false); err != nil {
					t.Fatalf("syncFulltext: %v", err)
				}
			}
			data, ok, err := db.Fulltext("ATT1")
			if err != nil || !ok || !strings.Contains(string(data), "new text") {
				t.Fatalf("Fulltext(ATT1) = %s (ok=%v, err=%v), want the new text", data, ok, err)
			}
		})
	}
}

// A version-0 document is fetched on every pass. When the plane no longer has
// its text the stored copy stays; any other failure stays a failure.
func TestSyncFulltextKeepsCopyOfMissingUnsyncedDocument(t *testing.T) {
	var status atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/fulltext", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ATT1":0}`)
	})
	mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_, _ = io.WriteString(w, `{"content":"kept text"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	status.Store(http.StatusOK)
	if err := syncFulltext(context.Background(), c, db, false); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	status.Store(http.StatusNotFound)
	for _, full := range []bool{false, true} {
		if err := syncFulltext(context.Background(), c, db, full); err != nil {
			t.Fatalf("pass over missing text (full=%v): %v", full, err)
		}
	}
	data, ok, err := db.Fulltext("ATT1")
	if err != nil || !ok || !strings.Contains(string(data), "kept text") {
		t.Fatalf("Fulltext(ATT1) = %s (ok=%v, err=%v), want the stored copy", data, ok, err)
	}
	status.Store(http.StatusForbidden)
	if err := syncFulltext(context.Background(), c, db, false); err == nil {
		t.Fatal("pass over forbidden text succeeded")
	}
	status.Store(http.StatusNotFound)
	other := httptest.NewServer(mux)
	defer other.Close()
	otherClient := client.New(&config.Config{BaseURL: other.URL}, 5*time.Second, 0)
	otherClient.NoCache = true
	for _, full := range []bool{false, true} {
		if err := syncFulltext(t.Context(), otherClient, db, full); err == nil {
			t.Fatalf("accepted another source's text for a missing document (full=%v)", full)
		}
	}
}

// A 200 that is not a full-text document must not be stored as the text, nor
// move the checkpoint past the document.
func TestSyncFulltextRefusesABodyThatIsNotADocument(t *testing.T) {
	for _, body := range []string{"<html>Sign in</html>", "", `{"message":"Bad gateway"}`} {
		mux := http.NewServeMux()
		mux.HandleFunc("/fulltext", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified-Version", "3")
			_, _ = io.WriteString(w, `{"ATT1":3}`)
		})
		mux.HandleFunc("/items/ATT1/fulltext", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		srv := httptest.NewServer(mux)
		c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
		c.NoCache = true
		db := syncTestOpenStore(t)
		err := syncFulltext(context.Background(), c, db, false)
		_, stored, ferr := db.Fulltext("ATT1")
		version, _, verr := db.StoredLibraryVersionContext(context.Background(), "fulltext")
		if err == nil || stored || version != 0 || ferr != nil || verr != nil {
			t.Errorf("body %q: err %v, stored %v, checkpoint %d (%v, %v); want an error and nothing stored", body, err, stored, version, ferr, verr)
		}
		db.Close()
		srv.Close()
	}
}
