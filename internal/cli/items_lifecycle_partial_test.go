// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestItemLifecyclePartialRunExitsPartial(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd  func(*rootFlags) *cobra.Command
		args []string
	}{
		"delete":      {newItemsDeleteCmd, []string{"ITEMKEY2", "ITEMKEY3"}},
		"restore":     {newItemsRestoreCmd, []string{"ITEMKEY2", "ITEMKEY3"}},
		"trash empty": {newItemsTrashEmptyCmd, nil},
	} {
		t.Run(name, func(t *testing.T) {
			deleted := "0"
			if name == "restore" {
				deleted = "1"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/items/trash"):
					_, _ = w.Write([]byte(`[{"key":"ITEMKEY2","version":1,"meta":{"numChildren":0}},{"key":"ITEMKEY3","version":1,"meta":{"numChildren":0}}]`))
				case r.Method == http.MethodGet:
					w.Header().Set("Last-Modified-Version", "1")
					_, _ = w.Write([]byte(`{"version":1,"data":{"deleted":` + deleted + `}}`))
				case strings.HasSuffix(r.URL.Path, "ITEMKEY3"):
					http.Error(w, "rejected", http.StatusBadRequest)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			env, err := runKeyed(t, tc.cmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}), "", tc.args...)
			if env.Result == nil || env.Result.Summary.Applied != 1 {
				t.Fatalf("result = %+v, err = %v, want one applied", env.Result, err)
			}
			if ExitCode(err) != 13 {
				t.Fatalf("exit = %d (%v), want 13", ExitCode(err), err)
			}
		})
	}
}
