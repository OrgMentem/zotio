// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// A write result over the transport budget is cut to its start. The agent must
// still learn what happened and which run ID undoes it.
func TestTruncatedWriteResultKeepsOutcomeAndRunID(t *testing.T) {
	rootFactory := func() *cobra.Command {
		root := &cobra.Command{Use: "zotio", SilenceErrors: true, SilenceUsage: true}
		root.AddCommand(&cobra.Command{Use: "write", RunE: func(cmd *cobra.Command, _ []string) error {
			ops := make([]mutation.Op, 300)
			for i := range ops {
				key := fmt.Sprintf("KEY%05d", i)
				ops[i] = mutation.Op{ID: key, Key: key, Kind: "item_update",
					Changes: []mutation.Change{{Field: "tags", Add: strings.Repeat("x", 300)}},
					Apply: func() (string, any, error) {
						if i == 299 {
							return "failed", "boom", errors.New("boom")
						}
						return "applied", nil, nil
					}}
			}
			env, runErr := mutation.Run(mutation.Options{Yes: true, MaxChanges: 500, ContinueOnError: true}, "scratch", ops)
			env.Journal = map[string]any{"run_id": "RUN-123"}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(env); err != nil {
				return err
			}
			return runErr
		}})
		return root
	}
	text := toolResultText(t, runMirroredInProcess(context.Background(), rootFactory, []string{"write"}, nil))
	if !strings.Contains(text, `"truncated":true`) {
		t.Fatalf("result was not truncated, so this test proves nothing: %.300s", text)
	}
	for _, want := range []string{"RUN-123", `\"failed\":1`, "do not run it again"} {
		if !strings.Contains(text, want) {
			t.Errorf("truncated result lost %q: %.900s", want, text)
		}
	}
}
