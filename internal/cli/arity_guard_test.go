// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// joinsPositionals are the commands that join every word into one value
// although Use names a single positional. Variadic commands say so with "..."
// in Use and need no entry.
var joinsPositionals = map[string]string{
	"search":             "joins the words into one query",
	"annotations search": "joins the words into one query",
	"which":              "joins the words into one capability query",
	"feedback":           "joins the words into one feedback text",
}

// Surplus positionals must fail before a read or a mutation can reach Zotero.
// Cobra runs Args before every hook and RunE, so a command that takes none or a
// fixed number must refuse one more there.
func TestArityGuardsRefuseSurplusBeforeRunE(t *testing.T) {
	root := RootCmd()
	checked, claimed := 0, map[string]bool{}
	var walk func(*cobra.Command)
	walk = func(parent *cobra.Command) {
		for _, cmd := range parent.Commands() {
			path := strings.TrimPrefix(cmd.CommandPath(), root.Name()+" ")
			if path == "help" || path == "completion" {
				continue
			}
			walk(cmd)
			if !cmd.Runnable() || strings.Contains(useFlagGroupRE.ReplaceAllString(cmd.Use, " "), "...") {
				continue
			}
			// A valid Zotero key, so that only the count can be at fault.
			args := slices.Repeat([]string{"ABCD2345"}, len(positionalSpecs(cmd))+1)
			if _, ok := joinsPositionals[path]; ok {
				claimed[path] = true
				if err := cmd.ValidateArgs(args); err != nil {
					t.Errorf("%s is listed in joinsPositionals but refuses %d words: %v", path, len(args), err)
				}
				continue
			}
			checked++
			if err := cmd.ValidateArgs(args[1:]); err != nil {
				t.Errorf("%s (Use %q) refuses the %d positional(s) its Use names: %v", path, cmd.Use, len(args)-1, err)
			}
			if cmd.ValidateArgs(args) == nil {
				t.Errorf("%s (Use %q) accepts a surplus positional; declare an Args validator", path, cmd.Use)
			}
		}
	}
	walk(root)
	if checked < 100 {
		t.Fatalf("checked only %d commands; the walk is broken", checked)
	}
	for path := range joinsPositionals {
		if !claimed[path] {
			t.Errorf("joinsPositionals names %q, which is not a runnable non-variadic command", path)
		}
	}
}

func TestAritySearchJoinsQueryTokens(t *testing.T) {
	var queries []string
	ctr := &readSingleKeyCounter{}
	ctr.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctr.requests++
		queries = append(queries, r.URL.Query().Get("q"))
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = fmt.Fprint(w, `[]`)
	}))
	t.Cleanup(ctr.server.Close)

	out, err := executeReadSingleKeyCmd(t, ctr, newSearchCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true}), "machine", "learning")
	if err != nil {
		t.Fatalf("search machine learning: %v (output=%q)", err, out)
	}
	if ctr.requests != 1 || len(queries) != 1 || queries[0] != "machine learning" {
		t.Errorf("live search: requests = %d, queries = %q; want one request with q=machine learning", ctr.requests, queries)
	}
}
