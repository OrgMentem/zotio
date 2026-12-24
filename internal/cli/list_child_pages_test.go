// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// The Web API returns 25 rows when a request names no limit.
func TestChildListCommandsReadEveryPage(t *testing.T) {
	const total = 130
	for _, tc := range []struct {
		name, parent, list, key string
		cmd                     func(*rootFlags) *cobra.Command
	}{
		{name: "items children", parent: "/items/PARENT22", list: "/items/PARENT22/children", key: "PARENT22", cmd: newItemsChildrenCmd},
		{name: "collections subcollections", parent: "/collections/COLL2222", list: "/collections/COLL2222/collections", key: "COLL2222", cmd: newCollectionsSubcollectionsCmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case tc.parent:
					fmt.Fprintf(w, `{"key":%q,"version":1,"data":{"key":%q}}`, tc.key, tc.key)
				case tc.list:
					limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
					if limit <= 0 {
						limit = 25
					}
					start, _ := strconv.Atoi(r.URL.Query().Get("start"))
					rows := []string{}
					for i := start; i < min(start+min(limit, 100), total); i++ {
						rows = append(rows, fmt.Sprintf(`{"key":"CH%06d","version":1,"data":{"key":"CH%06d"}}`, i, i))
					}
					w.Header().Set("Total-Results", strconv.Itoa(total))
					fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL)

			cmd := tc.cmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: 5 * time.Second, configPath: testConfigFile(t, srv.URL)})
			cmd.SetArgs([]string{tc.key})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			var env struct {
				Results []json.RawMessage `json:"results"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil || len(env.Results) != total {
				t.Fatalf("rows = %d, err = %v, want %d", len(env.Results), err, total)
			}
		})
	}
}
