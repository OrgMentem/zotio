// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
)

func TestCreateItemWriteTokenSurvivesMidnight(t *testing.T) {
	before := map[string]any{"itemType": "webpage", "title": "T", "accessDate": "2026-08-01"}
	after := map[string]any{"itemType": "webpage", "title": "T", "accessDate": "2026-08-02"}
	if createItemWriteToken(before) != createItemWriteToken(after) || before["accessDate"] != "2026-08-01" {
		t.Fatal("a rerun on the next day must send the same token and the item its own date")
	}
	if createItemWriteToken(before) == createItemWriteToken(map[string]any{"itemType": "webpage", "title": "U"}) {
		t.Fatal("another item must get another token")
	}
}

// The PDF of a --fetch-pdf run comes from desktop only, so on another route
// nothing may be created: the advised rerun would make a second item.
func TestSingleItemCreateRefusesFetchPDFBeforeTheItemExists(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = io.WriteString(w, `{"successful":{"0":{"key":"ABCD2345"}},"success":{"0":"ABCD2345"},"unchanged":{},"failed":{}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	cmd := &cobra.Command{Use: "pmid"}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := runSingleItemCreate(cmd, &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}, singleItemCreate{
		operation: "import.pmid", key: "1", source: "PubMed", fetchPDF: true,
		item: map[string]any{"itemType": "journalArticle", "title": "T"},
	})
	if err == nil || requests != 0 {
		t.Fatalf("err = %v after %d requests, want a refusal before any write", err, requests)
	}
}
