// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/cliutil"
	"zotio/internal/mutation"
)

// collectionTreePlane is a fake Zotero with the collection RTCLAAA2 at version
// 7 in a library at version 40. children holds the listing rows by parent key.
type collectionTreePlane struct {
	mu       sync.Mutex
	meta     string // the root's meta object
	children map[string][]string
	total    string   // Total-Results sent instead of the true one
	noTotal  []string // parents whose listing carries no Total-Results
	fail     map[string]int
	writes   []string
}

func (p *collectionTreePlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Zotero-Server-ID", localTestServerID)
	path := strings.TrimPrefix(r.URL.Path, "/api")
	if path == "/" {
		return
	}
	path = strings.TrimPrefix(path, "/users/0/collections/")
	if r.Method != http.MethodGet {
		p.writes = append(p.writes, r.Method+" "+path+" "+r.Header.Get("If-Unmodified-Since-Version"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	parent, isListing := strings.CutSuffix(path, "/collections")
	switch {
	case path == "RTCLAAA2":
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = fmt.Fprintf(w, `{"key":"RTCLAAA2","version":7,"data":{"name":"Root"},"meta":%s}`, p.meta)
	case isListing && p.fail[parent] != 0:
		http.Error(w, "refused", p.fail[parent])
	case isListing:
		rows := p.children[parent]
		total := strconv.Itoa(len(rows))
		if p.total != "" {
			total = p.total
		}
		if !slices.Contains(p.noTotal, parent) {
			w.Header().Set("Total-Results", total)
		}
		w.Header().Set("Last-Modified-Version", "40")
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		rows = rows[min(start, len(rows)):]
		rows = rows[:min(len(rows), zoteroPageMax)]
		_, _ = io.WriteString(w, "["+strings.Join(rows, ",")+"]")
	default:
		http.NotFound(w, r)
	}
}

// startCollectionTreePlane serves p at a base URL that is not the desktop's.
func startCollectionTreePlane(t *testing.T, p *collectionTreePlane) {
	t.Helper()
	fastRetryBackoff(t)
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "test-key")
}

func plannedSubcollections(t *testing.T, env mutation.Envelope) any {
	t.Helper()
	if len(env.Plan.Operations) != 1 {
		t.Fatalf("plan = %+v, want one operation", env.Plan)
	}
	for _, change := range env.Plan.Operations[0].Changes {
		if change.Field == "subcollections" {
			return change.Remove
		}
	}
	t.Fatalf("changes = %+v, want a subcollections count", env.Plan.Operations[0].Changes)
	return nil
}

func deletePreviewFlags() *rootFlags {
	return &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}
}

// The live child count can be zero or absent while trashed children exist, and
// the delete destroys those and what is below them.
func TestCollectionsDeletePreviewCountsTrashedDescendantsBehindAZeroCount(t *testing.T) {
	for name, meta := range map[string]string{
		"zero": `{"numCollections":0}`, "missing": `{}`, "null": `{"numCollections":null}`, "no meta": `null`,
	} {
		t.Run(name, func(t *testing.T) {
			startCollectionTreePlane(t, &collectionTreePlane{meta: meta, children: map[string][]string{
				"RTCLAAA2": {`{"key":"TRSHAAA2","data":{"deleted":true},"meta":{"numCollections":0}}`},
				"TRSHAAA2": {`{"key":"GRANDAA2","data":{},"meta":{"numCollections":0}}`},
				"GRANDAA2": {`{"data":{"key":"GREATAA2","deleted":1}}`},
			}})
			env, err := runKeyed(t, newCollectionsDeleteCmd(deletePreviewFlags()), "", "RTCLAAA2")
			if err != nil {
				t.Fatal(err)
			}
			if got := plannedSubcollections(t, env); got != float64(3) {
				t.Errorf("subcollections = %v, want 3", got)
			}
			// This plane lists the trash, so the count needs no reservation.
			if op := env.Plan.Operations[0]; len(env.Warnings) != 0 || op.Detail != nil {
				t.Errorf("warnings = %q, detail = %v, want none", env.Warnings, op.Detail)
			}
		})
	}
}

func TestCollectionsDeletePreviewCountsEveryPageBehindAZeroCount(t *testing.T) {
	var rows []string
	for i := range zoteroPageMax + 1 {
		rows = append(rows, fmt.Sprintf(`{"key":"SC%06d","data":{"deleted":true}}`, i))
	}
	startCollectionTreePlane(t, &collectionTreePlane{meta: `{"numCollections":0}`, children: map[string][]string{"RTCLAAA2": rows}})
	env, err := runKeyed(t, newCollectionsDeleteCmd(deletePreviewFlags()), "", "RTCLAAA2")
	if err != nil {
		t.Fatal(err)
	}
	if got := plannedSubcollections(t, env); got != float64(zoteroPageMax+1) {
		t.Fatalf("subcollections = %v, want %d", got, zoteroPageMax+1)
	}
}

// A repeated preview describes the library as it is now, not a cached page.
func TestCollectionsDeletePreviewIsNotCached(t *testing.T) {
	plane := &collectionTreePlane{meta: `{"numItems":1,"numCollections":0}`}
	startCollectionTreePlane(t, plane)
	for want := range 2 {
		plane.mu.Lock()
		plane.meta = fmt.Sprintf(`{"numItems":%d,"numCollections":%d}`, want, want)
		if want > 0 {
			plane.children = map[string][]string{"RTCLAAA2": {`{"key":"CHILDAA2"}`}}
		}
		plane.mu.Unlock()
		env, err := runKeyed(t, newCollectionsDeleteCmd(deletePreviewFlags()), "", "RTCLAAA2")
		if err != nil {
			t.Fatal(err)
		}
		if got := plannedSubcollections(t, env); got != float64(want) {
			t.Fatalf("subcollections = %v, want %d", got, want)
		}
	}
}

// An apply never deletes when the answers contradict each other, because the
// plan would misstate what is destroyed.
func TestCollectionsDeleteRefusesAnInconsistentSubtree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plane *collectionTreePlane
		exit  int
		want  string
	}{
		{"root count above its listing", &collectionTreePlane{
			meta:     `{"numCollections":2}`,
			children: map[string][]string{"RTCLAAA2": {`{"key":"CHILDAA2"}`}},
		}, 9, "RTCLAAA2 reports 2 subcollections but Zotero listed 1"},
		{"root count with an empty listing", &collectionTreePlane{
			meta: `{"numCollections":1}`,
		}, 9, "RTCLAAA2 reports 1 subcollections but Zotero listed 0"},
		{"descendant count above its listing", &collectionTreePlane{
			meta:     `{"numCollections":1}`,
			children: map[string][]string{"RTCLAAA2": {`{"key":"CHILDAA2","meta":{"numCollections":1}}`}},
		}, 9, "CHILDAA2 reports 1 subcollections but Zotero listed 0"},
		{"one collection under two parents", &collectionTreePlane{
			meta: `{"numCollections":2}`,
			children: map[string][]string{
				"RTCLAAA2": {`{"key":"CHILDAA2"}`, `{"key":"CHILDAA3"}`},
				"CHILDAA2": {`{"key":"GRANDAA2"}`},
				"CHILDAA3": {`{"key":"GRANDAA2"}`},
			},
		}, 9, "GRANDAA2 occurs twice"},
		{"the root below itself", &collectionTreePlane{
			meta:     `{"numCollections":0}`,
			children: map[string][]string{"RTCLAAA2": {`{"key":"CHILDAA2"}`}, "CHILDAA2": {`{"key":"RTCLAAA2"}`}},
		}, 9, "RTCLAAA2 occurs twice"},
		{"zero count and an incomplete listing", &collectionTreePlane{
			meta: `{"numCollections":0}`, total: "1",
		}, 5, "Total-Results is 1"},
		{"zero count and a missing listing", &collectionTreePlane{
			meta: `{"numCollections":0}`, fail: map[string]int{"RTCLAAA2": http.StatusNotFound},
		}, 3, "fetching subcollections for RTCLAAA2"},
		{"zero count and a forbidden listing", &collectionTreePlane{
			meta: `{"numCollections":0}`, fail: map[string]int{"RTCLAAA2": http.StatusForbidden},
		}, 4, "fetching subcollections for RTCLAAA2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startCollectionTreePlane(t, tc.plane)
			flags := semanticsFlags()
			// A vanished listing is no proof that the collection is gone.
			flags.allowDestructive, flags.ignoreMissing = true, true
			_, err := runSemanticsCmd(newCollectionsDeleteCmd(flags), "", "RTCLAAA2")
			if ExitCode(err) != tc.exit || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v (exit %d), want exit %d mentioning %q", err, ExitCode(err), tc.exit, tc.want)
			}
			if len(tc.plane.writes) != 0 {
				t.Errorf("writes = %v, want none", tc.plane.writes)
			}
		})
	}
}

// A listing without Total-Results can leave out a trashed child that the live
// count leaves out too. Whatever level it is on, the count is then a minimum.
func TestCollectionsDeleteMarksAnUnverifiedListingAsAMinimum(t *testing.T) {
	children := map[string][]string{
		"RTCLAAA2": {`{"key":"CHILDAA2","meta":{"numCollections":1}}`, `{"key":"CHILDAA3","meta":{"numCollections":0}}`},
		"CHILDAA2": {`{"key":"GRANDAA2","meta":{"numCollections":0}}`},
	}
	var fullPage []string
	for i := range zoteroPageMax {
		fullPage = append(fullPage, fmt.Sprintf(`{"key":"SC%06d"}`, i))
	}
	for _, tc := range []struct {
		name  string
		plane *collectionTreePlane
		count int
		apply bool
	}{
		{"empty root listing", &collectionTreePlane{meta: `{"numCollections":0}`, noTotal: []string{"RTCLAAA2"}}, 0, false},
		{"applied", &collectionTreePlane{meta: `{"numCollections":0}`, noTotal: []string{"RTCLAAA2"}}, 0, true},
		{"root listing that matches its count", &collectionTreePlane{meta: `{"numCollections":2}`, children: children, noTotal: []string{"RTCLAAA2"}}, 3, false},
		{"middle listing before verified ones", &collectionTreePlane{meta: `{"numCollections":2}`, children: children, noTotal: []string{"CHILDAA2"}}, 3, false},
		{"last leaf", &collectionTreePlane{meta: `{"numCollections":2}`, children: children, noTotal: []string{"GRANDAA2"}}, 3, false},
		{"full page and an empty one", &collectionTreePlane{meta: `{"numCollections":100}`, children: map[string][]string{"RTCLAAA2": fullPage}, noTotal: []string{"RTCLAAA2"}}, zoteroPageMax, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startCollectionTreePlane(t, tc.plane)
			flags := deletePreviewFlags()
			flags.yes = tc.apply
			env, err := runKeyed(t, newCollectionsDeleteCmd(flags), "", "RTCLAAA2")
			if err != nil {
				t.Fatal(err)
			}
			if got := plannedSubcollections(t, env); got != float64(tc.count) {
				t.Errorf("subcollections = %v, want %d", got, tc.count)
			}
			if exact, ok := env.Plan.Operations[0].Detail["subcollections_exact"]; !ok || exact != false {
				t.Errorf("detail = %v, want subcollections_exact false", env.Plan.Operations[0].Detail)
			}
			// This plane is not the desktop, so its trash warning would mislead.
			if !slices.Equal(env.Warnings, []string{unverifiedSubcollectionsWarning}) {
				t.Errorf("warnings = %q, want only the unverified listing", env.Warnings)
			}
			var wantWrites []string
			if tc.apply {
				wantWrites = []string{"DELETE RTCLAAA2 7"}
			} else if line := collectionWriteLine("delete", "deleted")(env); !strings.Contains(line, fmt.Sprintf("(at least %d subcollections)", tc.count)) {
				t.Errorf("line = %q, want the count as a minimum", line)
			}
			if !slices.Equal(tc.plane.writes, wantWrites) {
				t.Errorf("writes = %v, want %v", tc.plane.writes, wantWrites)
			}
		})
	}
}

// The delete stays guarded by the collection's own version, not by the library
// version of the listings.
func TestCollectionsDeleteKeepsTheVersionGuardAfterTheListing(t *testing.T) {
	plane := &collectionTreePlane{meta: `{"numCollections":0}`, children: map[string][]string{"RTCLAAA2": {`{"key":"TRSHAAA2","data":{"deleted":true}}`}}}
	startCollectionTreePlane(t, plane)
	flags := semanticsFlags()
	flags.allowDestructive = true
	if _, err := runSemanticsCmd(newCollectionsDeleteCmd(flags), "", "RTCLAAA2"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DELETE RTCLAAA2 7"}; !slices.Equal(plane.writes, want) {
		t.Fatalf("writes = %v, want %v", plane.writes, want)
	}
}

// Zotero desktop leaves trashed subcollections out of the count and out of the
// listing, so a count from it is a minimum and must say so.
func TestCollectionsDeleteOnTheDesktopSaysThatTrashedSubcollectionsAreNotCounted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantWrites []string
		noTotal    []string
	}{
		{name: "preview without a write key"},
		{name: "preview of an unverified listing", noTotal: []string{"CHILDAA2"}},
		{name: "refused without the opt-in", args: []string{"--allow-destructive=false"}},
		{name: "preview via local", args: []string{"--via", "local"}},
		{name: "apply via local", args: []string{"--via", "local", "--yes"}, wantWrites: []string{"DELETE RTCLAAA2 7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			setMutationCLIEndpoint(t, "http://localhost:23119/api/users/0")
			t.Setenv("ZOTERO_API_KEY", "")
			t.Setenv("ZOTERO_USER_ID", "")
			plane := &collectionTreePlane{noTotal: tc.noTotal, meta: `{"numCollections":1}`, children: map[string][]string{"RTCLAAA2": {`{"key":"CHILDAA2","data":{},"meta":{"numCollections":0}}`}}}
			srv := httptest.NewServer(plane)
			t.Cleanup(srv.Close)
			redirectConnectorDialsToFixture(t, srv)
			if err := cliutil.SaveLocalWriteKey(localTestServerID, "local-key"); err != nil {
				t.Fatal(err)
			}
			root := RootCmd()
			var out, stderr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&stderr)
			root.SetArgs(append([]string{"collections", "delete", "RTCLAAA2", "--json", "--allow-destructive"}, tc.args...))
			err := root.Execute()
			if refused := slices.Contains(tc.args, "--allow-destructive=false"); (err != nil) != refused {
				t.Fatalf("err = %v\n%s%s", err, &out, &stderr)
			}
			var env mutation.Envelope
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("decode %q: %v", out.String(), err)
			}
			if got := plannedSubcollections(t, env); got != float64(1) {
				t.Errorf("subcollections = %v, want the 1 that is listed", got)
			}
			if exact, ok := env.Plan.Operations[0].Detail["subcollections_exact"]; !ok || exact != false {
				t.Errorf("detail = %v, want subcollections_exact false", env.Plan.Operations[0].Detail)
			}
			if env.Mode == "preview" && !strings.Contains(collectionWriteLine("delete", "deleted")(env), "at least 1") {
				t.Error("desktop preview must identify the count as a minimum")
			}
			wantWarnings := []string{uncountedSubcollectionsWarning}
			if tc.noTotal != nil {
				wantWarnings = append(wantWarnings, unverifiedSubcollectionsWarning)
			}
			if !slices.Equal(env.Warnings, wantWarnings) {
				t.Errorf("warnings = %q, want %q", env.Warnings, wantWarnings)
			}
			for _, warning := range wantWarnings {
				if !strings.Contains(stderr.String(), warning) {
					t.Errorf("stderr = %q, want %q", &stderr, warning)
				}
			}
			if !slices.Equal(plane.writes, tc.wantWrites) {
				t.Errorf("writes = %v, want %v", plane.writes, tc.wantWrites)
			}
		})
	}
}

func TestCollectionsDeleteRefusesChangeBetweenSiblingListings(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write: %s", r.Method)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		switch r.URL.Path {
		case "/users/0/collections/RTCLAAA2":
			_, _ = w.Write([]byte(`{"data":{"name":"Root"},"meta":{"numCollections":2}}`))
		case "/users/0/collections/RTCLAAA2/collections":
			_, _ = w.Write([]byte(`[{"key":"CHILDAA2"},{"key":"CHILDAA3"}]`))
		case "/users/0/collections/CHILDAA2/collections":
			_, _ = w.Write([]byte(`[]`))
		case "/users/0/collections/CHILDAA3/collections":
			// A grandchild moved from the second branch to the first.
			w.Header().Set("Last-Modified-Version", "8")
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected read: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "test-key")
	flags := semanticsFlags()
	flags.allowDestructive = true
	_, err := runSemanticsCmd(newCollectionsDeleteCmd(flags), "", "RTCLAAA2")
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "library changed") {
		t.Fatalf("delete after a subtree change: %v, want a precondition error", err)
	}
}

func TestCollectionsDeletePreviewCountsWholeSubtree(t *testing.T) {
	for _, failLeaf := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/users/0/collections/RTCLAAA2":
				w.Header().Set("Last-Modified-Version", "3")
				_, _ = w.Write([]byte(`{"data":{"name":"Root"},"meta":{"numCollections":1}}`))
			case "/users/0/collections/RTCLAAA2/collections":
				_, _ = w.Write([]byte(`[{"key":"CHILDAA2"}]`))
			case "/users/0/collections/CHILDAA2/collections":
				_, _ = w.Write([]byte(`[{"key":"GRANDAA2"}]`))
			case "/users/0/collections/GRANDAA2/collections":
				if failLeaf {
					http.Error(w, "boom", http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`[]`))
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		t.Setenv("HOME", t.TempDir())
		t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
		env, err := runKeyed(t, newCollectionsDeleteCmd(&rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}), "", "RTCLAAA2")
		srv.Close()
		if failLeaf {
			if ExitCode(err) != 3 {
				t.Fatalf("failed descendant read: err = %v (exit %d), want exit 3", err, ExitCode(err))
			}
			continue
		}
		if err != nil || len(env.Plan.Operations) != 1 {
			t.Fatalf("preview: %v, plan %+v", err, env.Plan)
		}
		for _, change := range env.Plan.Operations[0].Changes {
			if change.Field == "subcollections" && change.Remove != float64(2) {
				t.Fatalf("subcollections = %v, want 2", change.Remove)
			}
		}
	}
}
