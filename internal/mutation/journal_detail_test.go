// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mutation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// An op's Detail reaches the journal through both the op-level checkpoint
// and the final record, survives the fold, and an op without it serialises
// without a detail key.
func TestJournalOpDetailRoundTrip(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	detail := map[string]any{"provider": "CrossRef", "fields": []any{"DOI"}, "date": "2026-12-10"}
	withDetail := Op{ID: "missing_doi:ABCD2345", Key: "ABCD2345", Kind: "missing_doi", Changes: []Change{{Field: "DOI", Add: "10.1/x"}}, Detail: detail}
	plain := Op{ID: "missing_doi:EFGH2345", Key: "EFGH2345", Kind: "missing_doi", Changes: []Change{{Field: "DOI", Add: "10.1/y"}}}
	applied := func(op Op) ResultItem { return ResultItem{OpID: op.ID, Key: op.Key, Status: "applied"} }

	checkpoint, ok := BuildJournalCheckpoint("run-detail", "items enrich", "apply", withDetail, applied(withDetail), now)
	if !ok {
		t.Fatal("checkpoint not built")
	}
	if !reflect.DeepEqual(checkpoint.Ops[0].Detail, detail) {
		t.Fatalf("checkpoint detail = %#v, want %#v", checkpoint.Ops[0].Detail, detail)
	}
	if err := WriteEntry(dir, checkpoint); err != nil {
		t.Fatal(err)
	}
	// A run killed after the checkpoint still shows the detail.
	got, err := ReadEntry(dir, "run-detail")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Ops[0].Detail, detail) {
		t.Fatalf("folded checkpoint detail = %#v, want %#v", got.Ops[0].Detail, detail)
	}

	env := Envelope{RunID: "run-detail", Operation: "items enrich", Mode: "apply", OK: true,
		Plan:   Plan{Operations: []Op{withDetail, plain}},
		Result: &Result{Summary: ResultSummary{Attempted: 2, Applied: 2}, Items: []ResultItem{applied(withDetail), applied(plain)}}}
	final, ok := BuildJournalEntry(env, now)
	if !ok {
		t.Fatal("final entry not built")
	}
	if err := WriteEntry(dir, final); err != nil {
		t.Fatal(err)
	}
	got, err = ReadEntry(dir, "run-detail")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ops) != 2 || !reflect.DeepEqual(got.Ops[0].Detail, detail) || got.Ops[1].Detail != nil {
		t.Fatalf("final ops = %+v, want the detail on the first op only", got.Ops)
	}
	raw, err := os.ReadFile(filepath.Join(dir, JournalFileName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var last struct {
		Ops []map[string]json.RawMessage `json:"ops"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if _, has := last.Ops[1]["detail"]; has {
		t.Fatalf("an op without detail wrote a detail key: %s", lines[len(lines)-1])
	}
}
