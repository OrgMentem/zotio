// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
)

func TestStoredReplayPresent(t *testing.T) {
	const (
		digest  = "0123456789abcdef0123456789abcdef"
		lib     = `"library":{"type":"user","id":42},`
		parent  = `{"key":"PARENT22",` + lib + `"data":{"itemType":"book","title":"Edited"}}`
		child   = `{"key":"CHILD222",` + lib + `"data":{"key":"CHILD222","itemType":"attachment","linkMode":"imported_url","parentItem":"PARENT22","md5":"` + digest + `"}}`
		account = "users/42"
	)
	change := func(body, from, to string) string { return strings.Replace(body, from, to, 1) }
	unsigned := func(body string) string { return change(body, `"id":42`, `"id":0`) }
	for _, tc := range []struct {
		name, library, parent, child string
		present, wantErr             bool
	}{
		{"live", account, parent, child, true, false},
		{"unsigned", "", unsigned(parent), unsigned(child), true, false},
		{"no account metadata", "", change(parent, lib, ""), change(child, lib, ""), true, false},
		{"signed in since save", "", parent, child, true, false},
		{"stored file", account, parent, change(child, "imported_url", "imported_file"), true, false},
		{"upper case", account, parent, change(child, digest, strings.ToUpper(digest)), true, false},
		{"other account", "users/84", parent, child, false, false},
		{"parent gone", account, "404", child, false, false},
		{"child gone", account, parent, "404", false, false},
		{"trashed parent", account, change(parent, `"title"`, `"deleted":1,"title"`), child, false, false},
		{"trashed child", account, parent, change(child, `"md5"`, `"deleted":true,"md5"`), false, false},
		{"moved", "", unsigned(parent), change(unsigned(child), "PARENT22", "PARENT33"), false, false},
		{"different bytes", account, parent, change(child, digest, strings.Repeat("a", 32)), false, false},
		{"lost account", account, unsigned(parent), unsigned(child), false, true},
		{"mixed libraries", account, parent, change(child, "42", "84"), false, true},
		{"unexpected group", "", parent, change(child, "user", "group"), false, true},
		{"bad library", "", change(parent, "42", `"unknown"`), child, false, true},
		{"parent unavailable", account, "403", child, false, true},
		{"child unavailable", account, parent, "403", false, true},
		{"bad response", account, parent, "{", false, true},
		{"missing data", "", `{"key":"PARENT22"}`, child, false, true},
		{"wrong parent response", account, change(parent, "PARENT22", "PARENT33"), child, false, true},
		{"wrong child response", account, parent, change(child, "CHILD222", "CHILD333"), false, true},
		{"contradictory data key", account, parent, change(child, `"CHILD222","itemType"`, `"CHILD333","itemType"`), false, true},
		{"bad trash state", account, parent, change(child, `"md5"`, `"deleted":2,"md5"`), false, true},
		{"not attachment", account, parent, change(child, "attachment", "note"), false, true},
		{"missing owner", account, parent, change(child, "parentItem", "unknown"), false, true},
		{"linked", account, parent, change(child, "imported_url", "linked_file"), false, true},
		{"no hash", account, parent, change(child, "md5", "unknown"), false, true},
		{"bad hash", account, parent, change(child, digest, strings.Repeat("z", 32)), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body string
				switch r.Method + " " + r.URL.Path {
				case "GET /users/0/items/PARENT22":
					body = tc.parent
				case "GET /users/0/items/CHILD222":
					body = tc.child
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					return
				}
				switch body {
				case "404":
					w.WriteHeader(http.StatusNotFound)
				case "403":
					w.WriteHeader(http.StatusForbidden)
				default:
					_, _ = io.WriteString(w, body)
				}
			}))
			defer srv.Close()
			c := client.New(&config.Config{BaseURL: srv.URL + "/users/0"}, 5*time.Second, 0)
			got, err := storedReplayPresent(c, tc.library, "PARENT22", "CHILD222", digest)
			if got != tc.present || (err != nil) != tc.wantErr {
				t.Fatalf("got present=%t, err=%v; want present=%t, error=%t", got, err, tc.present, tc.wantErr)
			}
		})
	}
}
