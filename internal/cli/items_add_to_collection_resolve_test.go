// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestItemsAddToCollectionIgnoresNestedNamesake(t *testing.T) {
	srv := newCollectionFilingTestServer(t)
	srv.collectionsGet = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[{"key":"NESTAAA2","data":{"name":"Inbox","parentCollection":"PARENTA2"}}]`)
	}
	runItemsAddToCollectionTestCmd(t, srv, "ITEMAB23", "--collection-name", "Inbox")
	if srv.collectionCreates != 1 || stringSliceContains(srv.itemCollections, "NESTAAA2") {
		t.Fatalf("creates=%d item collections=%v, want a new top-level collection", srv.collectionCreates, srv.itemCollections)
	}
}

func TestItemsAddToCollectionRefusesAmbiguousName(t *testing.T) {
	srv := newCollectionFilingTestServer(t)
	srv.collectionsGet = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[{"key":"TOPBBBB2","data":{"name":"Inbox","parentCollection":false}},{"key":"TOPAAAA2","data":{"name":"Inbox"}}]`)
	}
	_, err := executeItemsAddToCollectionTestCmd(t, srv, "ITEMAB23", "--collection-name", "Inbox")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("err = %v, want a usage error", err)
	}
	for _, want := range []string{"TOPAAAA2", "TOPBBBB2", "items move"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if srv.collectionCreates != 0 || srv.itemPatchCount != 0 {
		t.Fatalf("wrote: creates=%d patches=%d", srv.collectionCreates, srv.itemPatchCount)
	}
}
