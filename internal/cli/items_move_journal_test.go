// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"zotio/internal/mutation"
)

// Another client removes the source membership between plan and apply. The run
// only added the target, so the journal (and so undo) must say only that.
func TestItemsMoveJournalsOnlyWhatApplyChanged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })

	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		collections := `["KEPAAAA2"]`
		if strings.Contains(r.URL.Path, "/items/") && gets.Add(1) == 1 {
			collections = `["FRMAAAA2","KEPAAAA2"]`
		}
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = w.Write([]byte(`{"key":"ITEMAAA2","version":7,"data":{"collections":` + collections + `}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	writePlaneTestMustRunMutationCmd(t, "move", newItemsMoveCmd, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "ITEMAAA2", "--from", "FRMAAAA2", "--to", "TGTAAAA2")

	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %+v, err %v", entries, err)
	}
	inverse, refused := mutation.InverseOps(entries[0])
	want := []mutation.Change{{Field: "collections", Remove: "TGTAAAA2"}}
	if len(refused) != 0 || len(inverse) != 1 || !reflect.DeepEqual(inverse[0].Changes, want) {
		t.Fatalf("inverse = %+v refused = %+v, want only %+v", inverse, refused, want)
	}
}
