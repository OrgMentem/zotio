// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"net/http"
	"testing"
)

// A trashed collection is listed by the API but must not take items, nor make
// the live collection of the same name ambiguous.
func TestAddToCollectionSkipsTrashedCollections(t *testing.T) {
	srv := newCollectionFilingTestServer(t)
	srv.collectionsGet = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[{"key":"AAAAAAA2","data":{"name":"Inbox","deleted":true}},{"key":"BBBBBBB2","data":{"name":"Inbox"}},{"key":"CCCCCCC2","data":{"name":"Gone","deleted":1}}]`)
	}
	c, err := (&rootFlags{configPath: testConfigFile(t, srv.server.URL+"/users/0")}).newClient()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Inbox": "BBBBBBB2", "Gone": ""} {
		key, err := topLevelCollectionKey(c, name)
		if err != nil || key != want {
			t.Errorf("topLevelCollectionKey(%q) = %q, %v; want %q", name, key, err, want)
		}
	}
}
