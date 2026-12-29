// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
		case "/users/0/collections/ROOTAAA2":
			_, _ = w.Write([]byte(`{"data":{"name":"Root"},"meta":{"numCollections":2}}`))
		case "/users/0/collections/ROOTAAA2/collections":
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
	_, err := runSemanticsCmd(newCollectionsDeleteCmd(flags), "", "ROOTAAA2")
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "library changed") {
		t.Fatalf("delete after a subtree change: %v, want a precondition error", err)
	}
}

func TestCollectionsDeletePreviewCountsWholeSubtree(t *testing.T) {
	for _, failLeaf := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/users/0/collections/ROOTAAA2":
				w.Header().Set("Last-Modified-Version", "3")
				_, _ = w.Write([]byte(`{"data":{"name":"Root"},"meta":{"numCollections":1}}`))
			case "/users/0/collections/ROOTAAA2/collections":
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
		env, err := runKeyed(t, newCollectionsDeleteCmd(&rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}), "", "ROOTAAA2")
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
