// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"
)

// readHealthIdentities returns a baseline file's identities, lowercased.
func readHealthIdentities(t *testing.T, path string) []string {
	t.Helper()
	file, ok, err := readHealthBaseline(path)
	if err != nil || !ok {
		t.Fatalf("read baseline: ok=%v err=%v", ok, err)
	}
	for i, identity := range file.Identities {
		file.Identities[i] = strings.ToLower(identity)
	}
	return file.Identities
}

// One paper with several notices is one retracted item, at its worst status.
func TestRetractionHealthFindingsOnePerItem(t *testing.T) {
	findings := retractionHealthFindings([]retractionCheckFinding{
		{ItemKey: "RET", Status: "correction"},
		{ItemKey: "RET", Status: "concern"},
		{ItemKey: "RET", Status: "retracted"},
		{ItemKey: "EOC", Status: "concern"},
	}, FindingSource{})
	got := map[string][]string{}
	for _, f := range findings {
		got[f.ItemKey] = append(got[f.ItemKey], sqlStringValue(f.Evidence["status"]))
	}
	if len(findings) != 2 || !slices.Equal(got["RET"], []string{"retracted"}) || !slices.Equal(got["EOC"], []string{"concern"}) {
		t.Fatalf("findings = %v, want one retracted RET and one concern EOC", got)
	}
}

// A partly failed retraction check carries prior identities forward, but not
// the status-less one of an item it did observe: that one would keep a later
// retraction of the item from counting as new.
func TestLibraryHealthPartialRetractionCheckDropsSupersededIdentity(t *testing.T) {
	seedRetractionDefaultStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"EOC","version":1,"data":{"key":"EOC","itemType":"journalArticle","title":"Concern","DOI":"10.777/concern"}}`),
		json.RawMessage(`{"key":"BAD","version":1,"data":{"key":"BAD","itemType":"journalArticle","title":"Unreachable","DOI":"10.777/bad"}}`),
	})
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.SaveSyncState("items", "", 2), db.Close()); err != nil {
		t.Fatalf("seed items checkpoint: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/works":
			_, _ = w.Write([]byte(`{"message":{}}`))
		case r.URL.EscapedPath() == "/works/10.777%2Fconcern":
			_, _ = w.Write([]byte(`{"message":{"DOI":"10.777/concern","updated-by":[{"DOI":"10.777/n","type":"expression_of_concern"}]}}`))
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	withBase(t, &crossrefRetractionBaseURL, srv.URL)

	path := filepath.Join(t.TempDir(), "baseline.json")
	data, err := json.Marshal(healthBaselineFile{SchemaVersion: 1, Identities: []string{"retracted_item\x00item\x00EOC", "retracted_item\x00item\x00BAD"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}
	if _, err := runLibraryHealthBaselineCmd(t, nil, "--for", "quick", "--check-retractions", "--fail-on", "none", "--write-baseline", path); err != nil {
		t.Fatalf("health: %v", err)
	}
	after := readHealthIdentities(t, path)
	if slices.Contains(after, "retracted_item\x00item\x00eoc") {
		t.Errorf("identities = %q, want the superseded status-less EOC identity dropped", after)
	}
	if !slices.Contains(after, "retracted_item\x00item\x00bad") {
		t.Errorf("identities = %q, want the unobserved BAD identity kept", after)
	}
}
