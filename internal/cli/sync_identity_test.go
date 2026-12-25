// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/store"
)

// identityObject is one library object as both planes render it.
func identityObject(key string, version, library int) string {
	return `{"key":"` + key + `","version":` + strconv.Itoa(version) +
		`,"library":{"type":"user","id":` + strconv.Itoa(library) + `},"data":{"key":"` + key +
		`","version":` + strconv.Itoa(version) + `,"itemType":"book","title":"t","name":"n"}}`
}

func identityMirrorKeys(t *testing.T, dbPath, resource string) []string {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ids, err := db.ResourceIDs(resource)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(ids))
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	return keys
}

// A live read through another plane carries that plane's object version, which
// would outrank every later copy from the mirror's plane.
func TestLiveReadFromAnotherPlaneDoesNotEnterTheMirror(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, identityObject("LIVE2345", 11973, 1))
	}))
	defer srv.Close()
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true
	read := func() {
		t.Helper()
		if _, _, err := resolveRead(context.Background(), c, &rootFlags{dataSource: "auto"}, "items", false, "/items/LIVE2345", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		seed   func(*store.Store) error
		cached []string
	}{
		{"synced from another plane", func(db *store.Store) error {
			return db.SaveLibraryVersion("items", "other", 3)
		}, []string{}},
		{"unfinished first pass of another plane", func(db *store.Store) error {
			if err := db.ResetLibraryVersionContext(context.Background(), "items", "", 0); err != nil {
				return err
			}
			return db.RestartSyncCursorContext(context.Background(), "items", `{"plane":"other"}`)
		}, []string{}},
		{"unfinished first pass of this plane", func(db *store.Store) error {
			return db.RestartSyncCursorContext(context.Background(), "items", `{"plane":"`+c.Plane()+`"}`)
		}, []string{"LIVE2345"}},
	} {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		err = tc.seed(db)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
		read()
		if got := identityMirrorKeys(t, dbPath, "items"); !slices.Equal(got, tc.cached) {
			t.Errorf("%s: cached = %v, want %v", tc.name, got, tc.cached)
		}
	}
}

// Demo mode keeps the sample library apart from whatever a live read returns.
func TestLiveReadInDemoModeLeavesTheSampleLibraryAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(demoEnvVar, "1")
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, identityObject("REAL2345", 7, 1))
	}))
	defer srv.Close()
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true
	if _, _, err := resolveRead(context.Background(), c, &rootFlags{dataSource: "auto"}, "items", false, "/items/REAL2345", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := identityMirrorKeys(t, dbPath, "items"); len(got) != 0 {
		t.Errorf("demo database holds %v after a live read, want nothing added", got)
	}
}

// Cached single reads do not make a list; an unfinished first pass answers
// with its prefix and says so.
func TestLocalListsNeedASyncOfTheListedResource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertReadCacheContext(context.Background(), "items", []json.RawMessage{json.RawMessage(identityObject("ONEK2345", 1, 1))}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertReadCacheContext(context.Background(), "tags", []json.RawMessage{json.RawMessage(`{"tag":"seen"}`)}); err != nil {
		t.Fatal(err)
	}
	flags := &rootFlags{dataSource: "local"}
	read := func(path string, f *rootFlags) (string, error) {
		var readErr error
		stderr := captureStderr(t, func() {
			_, _, readErr = resolveRead(context.Background(), nil, f, "items", false, path, nil, nil)
		})
		return stderr, readErr
	}
	lists := []string{"/items", "/items/top", "/items/ONEK2345/children", "/collections/COLL2345/items", "/collections/COLL2345/tags", "/tags"}
	for _, path := range lists {
		if _, err := read(path, flags); ExitCode(err) != 9 {
			t.Errorf("%s never synced: err = %v, want exit 9", path, err)
		}
	}
	if _, err := read("/items/ONEK2345", flags); err != nil {
		t.Errorf("key read: %v", err)
	}
	for _, resource := range []string{"items", "tags"} {
		if err := db.RestartSyncCursorContext(context.Background(), resource, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range lists {
		if stderr, err := read(path, flags); err != nil || stderr == "" {
			t.Errorf("%s unfinished: stderr = %q, err = %v; want an answer with a note", path, stderr, err)
		}
		if stderr, err := read(path, &rootFlags{dataSource: "local", quiet: true}); err != nil || !strings.Contains(stderr, "incomplete") {
			t.Errorf("%s unfinished --quiet: stderr = %q, err = %v; want the partial result named", path, stderr, err)
		}
	}
}
