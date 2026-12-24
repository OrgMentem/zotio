// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestItemsAddToCollectionAmbiguousCreateIsUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name          string
		postStatus    int
		reconcileFail bool
		wantUnknown   bool
		wantMessage   []string
	}{
		{"nothing listed", http.StatusInternalServerError, false, true, []string{"HTTP 500"}},
		{"reconciliation read fails", http.StatusInternalServerError, true, true, []string{"HTTP 500", "HTTP 403"}},
		{"explicit rejection", http.StatusBadRequest, false, false, nil},
		{"rejected inside HTTP 200", http.StatusOK, false, false, []string{"name is too long"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastRetryBackoff(t)
			t.Setenv("HOME", t.TempDir())
			var posted atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					posted.Store(true)
					if tc.postStatus == http.StatusOK {
						_, _ = fmt.Fprint(w, `{"successful":{},"success":{},"unchanged":{},"failed":{"0":{"code":400,"message":"name is too long"}}}`)
						return
					}
					http.Error(w, "nope", tc.postStatus)
				case r.URL.Path == "/users/0/collections":
					if tc.reconcileFail && posted.Load() {
						http.Error(w, "denied", http.StatusForbidden)
						return
					}
					_, _ = fmt.Fprint(w, "[]")
				default:
					w.Header().Set("Last-Modified-Version", "17")
					_, _ = fmt.Fprint(w, `{"key":"ITEMAB23","version":17,"data":{"collections":[]}}`)
				}
			}))
			t.Cleanup(srv.Close)

			out, err := executeItemsAddToCollectionTestCmdWithFlags(t, &collectionFilingTestServer{server: srv}, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "ITEMAB23", "--collection-name", "Inbox")
			if err == nil {
				t.Fatalf("create succeeded; out=%s", out)
			}
			env := decodeAddToCollectionEnvelope(t, out)
			create := env.Result.Items[0]
			reason, _ := create.Reason.(map[string]any)
			if create.Status != "failed" || (reason["committed"] == true) != tc.wantUnknown {
				t.Fatalf("create result = %+v, want failed with unknown=%v", create, tc.wantUnknown)
			}
			message, _ := reason["message"].(string)
			if reason == nil {
				message = fmt.Sprint(create.Reason)
			}
			for _, want := range tc.wantMessage {
				if !strings.Contains(message, want) {
					t.Errorf("message %q does not carry %q", message, want)
				}
			}
		})
	}
}
