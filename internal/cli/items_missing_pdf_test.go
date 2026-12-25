// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"zotio/internal/store"
)

// Without the parent_key index the check reads every attachment for every
// item, and a library of a few thousand items takes a minute.
func TestMissingPDFLooksChildrenUpByParent(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), t.TempDir()+"/data.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := localQueryStore{db}.QueryRawContext(context.Background(),
		`EXPLAIN QUERY PLAN SELECT i.id FROM resources i WHERE i.resource_type = 'items' AND `+noLivePDFChildSQL)
	if err != nil {
		t.Fatal(err)
	}
	if plan := fmt.Sprint(rows); !strings.Contains(plan, "SEARCH a USING INDEX idx_resources_parent_key") {
		t.Fatalf("plan = %s, want the children read by parent key", plan)
	}
}
