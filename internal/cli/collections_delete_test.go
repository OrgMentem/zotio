// Copyright 2026 OrgMentem. Licensed under MIT.

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

func TestCollectionsDeleteIgnoreMissingUsesResponseStatus(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == method {
					http.Error(w, "permission denied; previous request returned HTTP 404", http.StatusForbidden)
					return
				}
				w.Header().Set("Last-Modified-Version", "7")
				if strings.HasSuffix(r.URL.Path, "/collections") {
					_, _ = w.Write([]byte(`[]`))
					return
				}
				_, _ = w.Write([]byte(`{"key":"CLCTAB23","version":7,"data":{"name":"Reading"}}`))
			}))
			defer srv.Close()
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			flags := &rootFlags{yes: true, allowDestructive: true, ignoreMissing: true, maxChanges: -1}
			if _, err := runSemanticsCmd(newCollectionsDeleteCmd(flags), "", "CLCTAB23"); err == nil {
				t.Fatalf("%s 403 reported as an already-deleted collection", method)
			}
		})
	}
}

// An applied `collections delete` renders the standard mutation envelope, as
// `items delete` does, instead of the empty 204 body of the DELETE.
func TestCollectionsDeleteAppliedRendersMutationEnvelope(t *testing.T) {
	srv, _ := deleteVersionServer(t, "7")
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	cmd := newCollectionsDeleteCmd(&rootFlags{yes: true, allowDestructive: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"CLCTAB23"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("collections delete: %v", err)
	}
	if out.Len() == 0 {
		t.Fatal("applied collections delete printed nothing")
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode output %q: %v", out.String(), err)
	}
	if env.Operation != "collections.delete" || !env.OK {
		t.Fatalf("envelope operation = %q, ok = %v, want collections.delete and ok", env.Operation, env.OK)
	}
	if env.Result == nil || len(env.Result.Items) != 1 {
		t.Fatalf("envelope result = %+v, want one item", env.Result)
	}
	item := env.Result.Items[0]
	if item.Key != "CLCTAB23" || item.Status != "applied" {
		t.Errorf("result item = key %q status %q, want CLCTAB23 applied", item.Key, item.Status)
	}
}
