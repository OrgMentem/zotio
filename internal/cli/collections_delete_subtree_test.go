// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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
