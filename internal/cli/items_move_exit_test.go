// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A refused write exits with its HTTP class, not the engine's generic 1.
func TestItemsMoveForbiddenWriteExitsAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = w.Write([]byte(`{"key":"ITEMAAA2","version":7,"data":{"collections":[]}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	_, _, err := writePlaneTestRunMutationCmd(t, newItemsMoveCmd, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "ITEMAAA2", "--to", "TGTAAAA2")
	if ExitCode(err) != 4 {
		t.Fatalf("exit = %d, want 4; err = %v", ExitCode(err), err)
	}
}
