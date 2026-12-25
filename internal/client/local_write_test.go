// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zotio/internal/config"
)

func newLocalWriteTestClient(t *testing.T, key string, handler http.HandlerFunc) *Client {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New(&config.Config{BaseURL: srv.URL + "/api/users/0", ZoteroApiKey: "cloud-key"}, time.Second, 0)
	c.NoCache = true
	c.LocalWrite = &LocalWrite{ServerID: "S1", Key: key}
	return c
}

func TestLocalWriteSendsOnlyTheLocalKey(t *testing.T) {
	c := newLocalWriteTestClient(t, "local-key", func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if r.Method != http.MethodGet {
			want = "local-key"
		}
		if got := r.Header.Get("Zotero-API-Key"); got != want {
			t.Errorf("%s key = %q, want %q", r.Method, got, want)
		}
		if got := r.Header.Get(ServerIDHeader); got != "S1" {
			t.Errorf("%s server ID = %q", r.Method, got)
		}
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := c.Get("/items/AAAA2222", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.PatchWithHeaders("/items/AAAA2222", map[string]any{}, map[string]string{"If-Unmodified-Since-Version": "1"}); err != nil {
		t.Fatal(err)
	}
}

func TestLocalWriteErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		key, body string
		status    int
		want      LocalWriteProblem
		conflict  bool
	}{
		"no key":       {status: 200, want: LocalWriteKeyMissing},
		"rejected key": {key: "k", status: 401, body: "Invalid or expired API key", want: LocalWriteKeyRejected},
		"other server": {key: "k", status: 412, body: "Zotero-Server-ID does not match this server", want: LocalWriteServerChanged},
		"conflict":     {key: "k", status: 412, body: "item has been modified since specified version", conflict: true},
	} {
		t.Run(name, func(t *testing.T) {
			sent := false
			c := newLocalWriteTestClient(t, tc.key, func(w http.ResponseWriter, _ *http.Request) {
				sent = true
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, _, err := c.PatchWithHeaders("/items/AAAA2222", map[string]any{}, map[string]string{"If-Unmodified-Since-Version": "1"})
			var setup *LocalWriteError
			if tc.conflict {
				var apiErr *APIError
				if errors.As(err, &setup) || !errors.As(err, &apiErr) || apiErr.StatusCode != 412 {
					t.Fatalf("err = %v, want a plain 412", err)
				}
				return
			}
			if !errors.As(err, &setup) || setup.Problem != tc.want {
				t.Fatalf("err = %v, want problem %d", err, tc.want)
			}
			if tc.key == "" && sent {
				t.Fatal("a write without a key was sent")
			}
		})
	}
}

// Every Zotero profile has the same local URL, and the local route sends no
// cloud key. The record of a spent write token must still hold to one database.
func TestLocalWriteTokenScopeFollowsTheDatabase(t *testing.T) {
	scope := func(serverID, key string) string {
		c := New(&config.Config{BaseURL: "http://localhost:23119/api/users/0", ZoteroApiKey: "cloud-key"}, time.Second, 0)
		c.LocalWrite = &LocalWrite{ServerID: serverID, Key: key}
		got, err := c.WriteTokenScope()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if scope("profileA", "key") == scope("profileB", "key") {
		t.Error("two Zotero databases share one scope")
	}
	if scope("profileA", "old") != scope("profileA", "new") {
		t.Error("a new local key lost the scope of the database")
	}
}

func TestLocalWriteCompletesKeyedItems(t *testing.T) {
	c := newLocalWriteTestClient(t, "k", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/users/0") {
		case "/items":
			// The child of A pushed B off the page, and the trashed C is left out.
			w.Header().Set("Total-Results", "3")
			_, _ = io.WriteString(w, `[{"key":"A"},{"key":"CHILD"}]`)
		case "/items/B", "/items/C":
			_, _ = io.WriteString(w, `{"key":"`+r.URL.Path[len(r.URL.Path)-1:]+`"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	body, _, total, err := c.GetFromWriteBaseWithVersionAndHeader("/items", map[string]string{"itemKey": "A,B,C,GONE", "includeTrashed": "1"}, "Total-Results")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(body); got != `[{"key":"A"},{"key":"B"},{"key":"C"}]` || total != "3" {
		t.Fatalf("body = %s, total = %s", got, total)
	}
}
