// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "testing"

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
