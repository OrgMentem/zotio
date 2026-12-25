package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"zotio/internal/store"
)

// Without statistics SQLite can pick the item type index for the attachment
// lookup, which reads every attachment of the library once per item.
func TestLibraryPDFCoverageLooksUpAttachmentsByParent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := localQueryStore{db}.QueryRaw("EXPLAIN QUERY PLAN " + libraryPDFCoverageSQL)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for _, row := range rows {
		plan = append(plan, fmt.Sprint(row["detail"]))
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "SEARCH a USING INDEX idx_resources_parent_key") {
		t.Errorf("attachment lookup does not use the parent index:\n%s", got)
	}
}
