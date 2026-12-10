// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/mutation"
)

// An Extra holding a citation key, two provenance lines, a look-alike line
// and CRLF endings.
const enrichStripExtra = "Citation Key: smith2020\r\n" +
	"zotio: DOI added via CrossRef on 2026-01-02\r\n" +
	"zotio: my own note\r\n" +
	"zotio: abstract added via Semantic Scholar on 2026-02-03\r\n" +
	"last line"

const enrichStrippedExtra = "Citation Key: smith2020\r\nzotio: my own note\r\nlast line"

func TestEnrichStripProvenanceRemovesOnlyItsOwnLines(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"CRLF with a look-alike", enrichStripExtra, enrichStrippedExtra},
		{"provenance last", "Citation Key: a\nzotio: MeSH tags (3) added via PubMed (PMID 123) on 2026-03-04", "Citation Key: a"},
		{"trailing newline kept", "zotio: subject tags concept/X added via OpenAlex on 2026-03-04\nnote\n", "note\n"},
		{"only provenance", "zotio: DOI added via CrossRef on 2026-01-02\r\nzotio: volume+pages added via CrossRef on 2026-01-03", ""},
		{"unknown provider kept", "zotio: DOI added via Somewhere on 2026-01-02", "zotio: DOI added via Somewhere on 2026-01-02"},
		{"not a date kept", "zotio: DOI added via CrossRef on yesterday", "zotio: DOI added via CrossRef on yesterday"},
		{"indented kept", " zotio: DOI added via CrossRef on 2026-01-02", " zotio: DOI added via CrossRef on 2026-01-02"},
	} {
		if got, _ := enrichStripProvenance(tc.extra); got != tc.want {
			t.Errorf("%s: strip(%q) = %q, want %q", tc.name, tc.extra, got, tc.want)
		}
	}
}

// By default an applied enrichment leaves Extra byte-identical and the
// journal names the provider, the fields and the date.
func TestItemsEnrichDefaultApplyRecordsProvenanceInTheJournalOnly(t *testing.T) {
	plane := newEnrichUndoPlane(t, enrichStripExtra)
	runID := applyEnrichJournaledAs(t, plane, enrichUndoDOIProposal())
	if got := plane.field("extra"); got != enrichStripExtra {
		t.Fatalf("extra = %q, want it untouched", got)
	}
	if _, sent := plane.lastPatch()["extra"]; sent {
		t.Fatalf("PATCH = %v, want no extra field sent", plane.lastPatch())
	}

	cmd := newJournalCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"show", runID})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var entry mutation.JournalEntry
	if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
		t.Fatalf("decode %s: %v", out.String(), err)
	}
	want := map[string]any{"provider": "CrossRef", "fields": []any{"DOI"}, "date": time.Now().UTC().Format("2006-01-02")}
	if len(entry.Ops) != 1 || !reflect.DeepEqual(entry.Ops[0].Detail, want) {
		t.Fatalf("journal ops = %+v, want detail %v", entry.Ops, want)
	}

	// Undo still reverses the field without touching Extra.
	mustUndoJournalRun(t, runID)
	if plane.field("DOI") != "" || plane.field("extra") != enrichStripExtra {
		t.Fatalf("after undo DOI=%q extra=%q, want the DOI gone and Extra untouched", plane.field("DOI"), plane.field("extra"))
	}
}

func TestItemsEnrichProvenanceFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--missing-doi", "--provenance", "note"},
		{"--strip-provenance", "--missing-doi"},
		{"--strip-provenance", "--validate"},
	} {
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); ExitCode(err) != 2 {
			t.Errorf("%v: exit = %d (err %v), want usage 2", args, ExitCode(err), err)
		}
	}
}

// --strip-provenance previews, applies with --yes, asks no provider, removes
// exactly the provenance lines, and journal undo puts them back.
func TestItemsEnrichStripProvenanceAppliesAndUndoes(t *testing.T) {
	var providerRequests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(provider.Close)
	for _, base := range []*string{&enrichCrossRefBase, &enrichOpenAlexBase, &enrichSemanticScholarBase, &enrichUnpaywallBase, &enrichOpenCitationsBase, &importPubMedBase} {
		withBase(t, base, provider.URL)
	}
	plane := newEnrichUndoPlane(t, enrichStripExtra)
	extraJSON, err := json.Marshal(enrichStripExtra)
	if err != nil {
		t.Fatal(err)
	}
	seedMeshStore(t,
		`{"key":"K1","version":40,"data":{"key":"K1","itemType":"journalArticle","title":"T","extra":`+string(extraJSON)+`}}`,
		`{"key":"K2","version":4,"data":{"key":"K2","itemType":"journalArticle","title":"U","extra":"zotio: my own note"}}`)
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })

	env, err := runMeshEnrich(t, &rootFlags{asJSON: true, maxChanges: -1}, "--strip-provenance")
	if err != nil || len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Key != "K1" {
		t.Fatalf("preview: err=%v plan=%+v, want one op for K1", err, env.Plan.Operations)
	}
	if plane.patchCount() != 0 {
		t.Fatal("the preview wrote to the item")
	}

	env, err = runMeshEnrich(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--strip-provenance")
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("apply: err=%v env=%+v, want one applied write", err, env)
	}
	if got := plane.field("extra"); got != enrichStrippedExtra {
		t.Fatalf("extra = %q, want %q", got, enrichStrippedExtra)
	}
	if n := providerRequests.Load(); n != 0 {
		t.Fatalf("provider requests = %d, want none", n)
	}

	mustUndoJournalRun(t, latestJournalRunID(t, "items.enrich"))
	if got := plane.field("extra"); got != enrichStripExtra {
		t.Fatalf("extra after undo = %q, want the original %q", got, enrichStripExtra)
	}
}
