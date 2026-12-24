// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestItemsCreateRefusesConnectorTargetOnWebRoute(t *testing.T) {
	const plain = `[{"itemType":"book","title":"T"}]`
	for name, tc := range map[string]struct{ via, group, items, reason string }{
		"via web":        {via: "web", items: plain, reason: "--via web"},
		"keyed":          {via: "auto", items: `[{"itemType":"book","title":"T","key":"CALLERK2"}]`, reason: "client keys"},
		"group fallback": {via: "auto", group: "42", items: plain, reason: "group"},
	} {
		for _, yes := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				isolateItemsCreateConnectorEnv(t)
				var writes atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						writes.Add(1)
					}
					_, _ = w.Write([]byte(`{"success":{"0":"NEWKEY22"}}`))
				}))
				defer srv.Close()
				t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
				t.Setenv("ZOTERO_API_KEY", "fixture-key")
				flags := &rootFlags{asJSON: true, yes: yes, via: tc.via, group: tc.group, connectorTarget: "C5", maxChanges: -1}
				_, err := runKeyed(t, newItemsCreateCmd(flags), "", "--items", tc.items)
				if err == nil || ExitCode(err) != 2 {
					t.Fatalf("yes=%v: err = %v (exit %d), want usage error", yes, err, ExitCode(err))
				}
				if msg := err.Error(); !strings.HasPrefix(msg, "--connector-target needs the desktop connector, but this create goes through the Web API (") || !strings.Contains(msg, tc.reason) {
					t.Fatalf("error = %q, want the refusal naming %q", msg, tc.reason)
				}
				if writes.Load() != 0 {
					t.Fatalf("writes = %d, want none", writes.Load())
				}
			})
		}
	}
}
