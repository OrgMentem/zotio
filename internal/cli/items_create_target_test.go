// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

func TestItemsCreateConnectorSaveTarget(t *testing.T) {
	for _, tc := range []struct {
		name, target  string
		groupSelected bool
		earlier       []itemsCreateFixtureItem
		saves         int
		filed, key    string
		exit          int
	}{
		{name: "unlisted target saves nothing", target: "C99", exit: 2},
		{name: "personal library selected", saves: 1, key: "SAVEDNEW"},
		{name: "group library selected", groupSelected: true, saves: 1, filed: "L1", key: "SAVEDNEW"},
		{name: "earlier item is not adopted", earlier: []itemsCreateFixtureItem{{key: "EARLIER2", title: "Same Title"}}, saves: 1, key: "SAVEDNEW"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateItemsCreateConnectorEnv(t)
			fixture := newItemsCreateConnectorFixture(t, []itemsCreateFixtureItem{{key: "SAVEDNEW", title: "Same Title"}}, 0)
			fixture.groupSelected, fixture.earlier = tc.groupSelected, tc.earlier
			flags := &rootFlags{
				asJSON: true, yes: true, via: "connector", connectorTarget: tc.target, maxChanges: -1,
				timeout: 5 * time.Second, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
			}
			out, err := runItemsCreate(t, flags, "--items", `[{"itemType":"journalArticle","title":"Same Title"}]`)
			exit := 0
			if err != nil {
				exit = ExitCode(err)
			}
			if exit != tc.exit || fixture.saveItems != tc.saves || fixture.filedTarget != tc.filed {
				t.Fatalf("exit %d (%v), %d saves, filed in %q; want exit %d, %d saves, filed in %q", exit, err, fixture.saveItems, fixture.filedTarget, tc.exit, tc.saves, tc.filed)
			}
			if tc.key != "" && !strings.Contains(out, `"key": "`+tc.key+`"`) && !strings.Contains(out, `"key":"`+tc.key+`"`) || strings.Contains(out, "EARLIER2") {
				t.Fatalf("want key %q; out=%s", tc.key, out)
			}
		})
	}
}

func TestWriteBodiesRefuseInvalidUTF8(t *testing.T) {
	for _, tc := range []struct {
		args []string
		body string
	}{
		{[]string{"items", "create", "--stdin"}, `[{"itemType":"book","title":"M\xfcller"}]`},
		{[]string{"items", "create", "--items", `[{"itemType":"book","title":"M` + "\xfc" + `ller"}]`}, ""},
		{[]string{"items", "new", "--item-type", "book", "--stdin"}, `{"title":"M\xfcller"}`},
		{[]string{"items", "update", "ITEMAAA2", "--stdin"}, `{"title":"M\xfcller"}`},
		{[]string{"collections", "create", "--stdin"}, `[{"name":"M\xfcller"}]`},
		{[]string{"collections", "update", "CQLLAAA2", "--stdin"}, `{"name":"M\xfcller"}`},
	} {
		t.Run(strings.Join(tc.args[:2], " "), func(t *testing.T) {
			isolateItemsCreateConnectorEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"itemType":"book","title":""}`)
			}))
			defer srv.Close()
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/1")
			root := RootCmd()
			root.SilenceErrors, root.SilenceUsage = true, true
			root.SetArgs(append(tc.args, "--dry-run", "--json"))
			root.SetIn(strings.NewReader(strings.ReplaceAll(tc.body, `\xfc`, "\xfc")))
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := ExecuteRootInProcess(t.Context(), root)
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "valid UTF-8") {
				t.Fatalf("err = %v, want a UTF-8 usage error", err)
			}
		})
	}
}
