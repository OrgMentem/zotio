// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// A mistyped collection key must not read as a collection with nothing to
// report. Every command with --collection is run, so a new one has to join.
func TestEveryCollectionFlagRefusesAnUnknownKey(t *testing.T) {
	args := map[string][]string{
		"annotations export":   {"--data-source", "local"},
		"annotations timeline": {"--data-source", "local"},
		"items authors":        nil,
		"items enrich":         {"--missing-doi"},
		"items missing-pdf":    nil,
		"items retract-check":  nil,
		"items summarize":      nil,
		"tags inventory":       nil,
		"vault sync":           {"--vault", t.TempDir()},
	}
	seedCapabilityProbeStore(t)
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"EMPTYC22","version":1,"data":{"key":"EMPTYC22","name":"Empty"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	walkRunnableCommands(RootCmd(), func(path string, cmd *cobra.Command) {
		if cmd.LocalFlags().Lookup("collection") == nil {
			return
		}
		more, listed := args[path]
		if !listed {
			t.Errorf("%s has --collection; add it to this test", path)
			return
		}
		delete(args, path)
		words := append(append(strings.Fields(path), more...), "--collection")
		if out, err := runRootCommandOffline(t, append(words, "ZZZZ2222")...); ExitCode(err) != 3 {
			t.Errorf("%s with an unknown collection: exit %d, %v; want 3\n%s", path, ExitCode(err), err, out)
		}
		if out, err := runRootCommandOffline(t, append(words, "EMPTYC22")...); err != nil {
			t.Errorf("%s with an empty collection: %v; want success\n%s", path, err, out)
		}
	})
	for path := range args {
		t.Errorf("%s has no --collection flag any more; remove it from this test", path)
	}
}
