// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// A count read from the desktop API leaves annotations out and says so.
func TestItemsDeletePermanentWarnsThatAnnotationsAreNotCounted(t *testing.T) {
	for itemType, want := range map[string]bool{"attachment": true, "note": false} {
		t.Run(itemType, func(t *testing.T) {
			// The desktop base is answered in process; no socket is opened.
			saved := http.DefaultTransport
			http.DefaultTransport = authConfigRoundTripper(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if strings.HasSuffix(r.URL.Path, "/children") {
					_, _ = io.WriteString(rec, "[]")
				} else {
					rec.Header().Set("Last-Modified-Version", "3")
					_, _ = io.WriteString(rec, `{"key":"ABCD2345","version":3,"data":{"itemType":"`+itemType+`","contentType":"application/pdf","title":"T"},"meta":{"numChildren":0}}`)
				}
				resp := rec.Result()
				resp.Request = r
				return resp, nil
			})
			t.Cleanup(func() { http.DefaultTransport = saved })
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ZOTERO_API_KEY", "")
			t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
			t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
			cmd := newItemsDeleteCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"ABCD2345", "--permanent"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("preview: %v", err)
			}
			if got := strings.Contains(errOut.String(), "annotations"); got != want {
				t.Errorf("annotation warning = %v, want %v; stderr %q", got, want, errOut.String())
			}
		})
	}
}
