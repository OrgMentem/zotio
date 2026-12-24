// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zotio/internal/mutation"
)

// A rejected save wrote nothing, so a recent same-title item is not its result.
func TestItemsCreateConnectorRejectedSaveDoesNotAdoptSameTitle(t *testing.T) {
	isolateItemsCreateConnectorEnv(t)
	fixture := newItemsCreateConnectorFixture(t, []itemsCreateFixtureItem{{key: "UNRELATE", title: "Same Title"}}, 0)
	fixture.saveStatus = http.StatusBadRequest
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", maxChanges: -1,
		timeout: 5 * time.Second, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	stdout, err := runItemsCreate(t, flags, "--items", `[{"itemType":"journalArticle","title":"Same Title"},{"itemType":"journalArticle","title":"Other"}]`)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || strings.Contains(err.Error(), "inspect Zotero") {
		t.Fatalf("err = %v, want a definite HTTP 400 failure", err)
	}
	var env mutation.Envelope
	if decErr := json.Unmarshal([]byte(stdout), &env); decErr != nil {
		t.Fatalf("decode: %v: %s", decErr, stdout)
	}
	if env.Result == nil || env.Result.Summary.Failed != 2 || env.Result.Summary.Applied != 0 || env.Result.Summary.Conflicts != 0 {
		t.Fatalf("result = %+v, want 2 failed", env.Result)
	}
	if len(fixture.recoveryReqs) != 0 {
		t.Fatalf("recovery requests = %v, want none", fixture.recoveryReqs)
	}
}
