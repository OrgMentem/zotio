// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

const enrichPublishedDOI = "10.18653/2026.emnlp-main.2050"

// publishedVersionServer answers a CrossRef search with the published
// proceedings version of a paper.
func publishedVersionServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Shared Title Of A Paper"],"DOI":"` + enrichPublishedDOI + `","type":"proceedings-article","author":[{"family":"García"}],"published":{"date-parts":[[2026]]}}]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func seedEnrichPreprint(t *testing.T) {
	t.Helper()
	_ = seedEnrichWorkQueueStore(t, []json.RawMessage{json.RawMessage(
		`{"key":"PREP2345","version":1,"data":{"key":"PREP2345","itemType":"preprint","title":"Shared Title of a Paper","date":"2026-03-01","creators":[{"creatorType":"author","lastName":"Garcia","firstName":"Ana"}]}}`)})
}

// A preprint never takes its published version's DOI: the candidate is
// reported as guarded, with its DOI and the reason, and nothing is planned.
// --match title restores the title-only rule and plans it.
func TestItemsEnrichPreprintIsGuardedAgainstPublishedDOI(t *testing.T) {
	withBase(t, &enrichCrossRefBase, publishedVersionServer(t).URL)
	seedEnrichPreprint(t)
	args := []string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"}

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, args...)
	if err != nil {
		t.Fatalf("guarded run: %v", err)
	}
	if len(env.Plan.Operations) != 0 {
		t.Fatalf("plan = %+v, want the published DOI refused", env.Plan.Operations)
	}
	o := decodeEnrichOutcomes(t, journal)["PREP2345"]
	if o.Outcome != enrichOutcomeGuarded || o.CandidateDOI != enrichPublishedDOI || !strings.Contains(o.Reason, "published version") {
		t.Fatalf("outcome = %+v, want guarded naming the published version and its DOI", o)
	}
	var skipped []enrichOutcome
	if err := json.Unmarshal(journal["skipped"], &skipped); err != nil || len(skipped) != 1 || skipped[0].Outcome != enrichOutcomeGuarded {
		t.Fatalf("skipped = %s (err %v), want the guarded item listed", journal["skipped"], err)
	}

	env, _, err = runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, append(args, "--match", "title")...)
	if err != nil {
		t.Fatalf("--match title run: %v", err)
	}
	if len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Changes[0].Add != enrichPublishedDOI {
		t.Fatalf("plan = %+v, want the title-only rule to plan the DOI", env.Plan.Operations)
	}
}

func TestItemsEnrichMatchFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--missing-doi", "--match", "fuzzy"},
		{"--missing-abstract", "--match", "title"},
		{"--validate", "--refresh"},
	} {
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		if err := cmd.Execute(); ExitCode(err) != 2 {
			t.Errorf("%v: exit = %d (err %v), want usage 2", args, ExitCode(err), err)
		}
	}
}

func TestMatchEnrichCandidatesGuards(t *testing.T) {
	item := map[string]any{
		"itemType": "journalArticle",
		"title":    "A Study of Things",
		"date":     "2020",
		"creators": []any{map[string]any{"lastName": "Müller"}},
	}
	candidate := func(mutate func(*enrichCandidate)) []enrichCandidate {
		c := enrichCandidate{DOI: "10.1/c", Title: "A study of things", Family: "Muller", Year: 2020, WorkType: enrichWorkJournal, RawType: "journal-article"}
		mutate(&c)
		return []enrichCandidate{c}
	}
	cases := []struct {
		name       string
		candidates []enrichCandidate
		mode       string
		want       string
		reason     string
	}{
		{name: "everything agrees, diacritics folded", candidates: candidate(func(*enrichCandidate) {}), want: enrichOutcomeResolved},
		{name: "family name mismatch", candidates: candidate(func(c *enrichCandidate) { c.Family = "Smith" }), want: enrichOutcomeGuarded, reason: "first author"},
		{name: "display name ending in the family", candidates: candidate(func(c *enrichCandidate) { c.Family, c.AuthorName = "", "Hans Müller" }), want: enrichOutcomeResolved},
		{name: "display name family before a comma", candidates: candidate(func(c *enrichCandidate) { c.Family, c.AuthorName = "", "Müller, Hans" }), want: enrichOutcomeResolved},
		{name: "family only as a given name in a display name", candidates: candidate(func(c *enrichCandidate) { c.Family, c.AuthorName = "", "Müller Jones" }), want: enrichOutcomeGuarded, reason: "first author"},
		{name: "year off by one passes", candidates: candidate(func(c *enrichCandidate) { c.Year = 2021 }), want: enrichOutcomeResolved},
		{name: "year off by three", candidates: candidate(func(c *enrichCandidate) { c.Year = 2023 }), want: enrichOutcomeGuarded, reason: "more than one year"},
		{name: "preprint candidate for an article", candidates: candidate(func(c *enrichCandidate) { c.WorkType, c.RawType = enrichWorkPreprint, "posted-content" }), want: enrichOutcomeGuarded, reason: "is a preprint"},
		{name: "unknown candidate type does not block an article", candidates: candidate(func(c *enrichCandidate) { c.WorkType = "" }), want: enrichOutcomeResolved},
		{name: "missing author and year do not block", candidates: candidate(func(c *enrichCandidate) { c.Family, c.Year = "", 0 }), want: enrichOutcomeResolved},
		{name: "title rule ignores the guards", candidates: candidate(func(c *enrichCandidate) { c.Year = 2023 }), mode: enrichMatchTitle, want: enrichOutcomeResolved},
		{name: "two works pass", candidates: append(candidate(func(*enrichCandidate) {}), candidate(func(c *enrichCandidate) { c.DOI = "10.1/other" })...), want: enrichOutcomeAmbiguous, reason: "10.1/other"},
		{name: "one guarded, one passes", candidates: append(candidate(func(c *enrichCandidate) { c.DOI, c.Year = "10.1/old", 1990 }), candidate(func(*enrichCandidate) {})...), want: enrichOutcomeResolved},
		{name: "no exact title", candidates: candidate(func(c *enrichCandidate) { c.Title = "Another Study" }), want: enrichOutcomeNotFound},
		{name: "a hyphen is a word boundary", candidates: candidate(func(c *enrichCandidate) { c.Title = "A Study-of Things" }), want: enrichOutcomeResolved},
		{name: "a closed compound is another title", candidates: candidate(func(c *enrichCandidate) { c.Title = "A Studyof Things" }), want: enrichOutcomeNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == "" {
				mode = enrichMatchGuarded
			}
			got := matchEnrichCandidates(item, "CrossRef", tc.candidates, mode)
			if got.Outcome != tc.want || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("match = %+v, want %s with reason containing %q", got, tc.want, tc.reason)
			}
			if (got.DOI != "") != (tc.want == enrichOutcomeResolved) {
				t.Fatalf("DOI = %q for outcome %s", got.DOI, got.Outcome)
			}
			if tc.want == enrichOutcomeGuarded && got.CandidateDOI == "" {
				t.Fatalf("guarded match without the candidate DOI: %+v", got)
			}
		})
	}
}

// The guards read each provider's own type, author and year fields.
func TestResolveDOIGuardsReadProviderFields(t *testing.T) {
	preprint := map[string]any{"itemType": "preprint", "title": "Shared Title", "date": "2024", "creators": []any{map[string]any{"lastName": "Lee"}}}
	cases := []struct {
		name    string
		base    *string
		body    string
		resolve func(context.Context, *enrichSession, map[string]any) (enrichDOIMatch, error)
		want    string
	}{
		{
			name: "openalex crossref type", base: &enrichOpenAlexBase,
			body: `{"results":[{"doi":"https://doi.org/10.1/pub","title":"Shared Title","publication_year":2024,"type":"article","type_crossref":"journal-article","authorships":[{"author":{"display_name":"Min Lee"}}]}]}`,
			resolve: func(ctx context.Context, s *enrichSession, data map[string]any) (enrichDOIMatch, error) {
				return resolveDOIViaOpenAlex(ctx, s, data, "")
			},
			want: enrichOutcomeGuarded,
		},
		{
			name: "openalex arXiv DOI is the preprint", base: &enrichOpenAlexBase,
			body: `{"results":[{"doi":"https://doi.org/10.48550/arXiv.2401.00001","title":"Shared Title","publication_year":2024,"type":"article","authorships":[{"author":{"display_name":"Min Lee"}}]}]}`,
			resolve: func(ctx context.Context, s *enrichSession, data map[string]any) (enrichDOIMatch, error) {
				return resolveDOIViaOpenAlex(ctx, s, data, "")
			},
			want: enrichOutcomeResolved,
		},
		{
			name: "semantic scholar published version of an arXiv paper", base: &enrichSemanticScholarBase,
			body:    `{"data":[{"title":"Shared Title","year":2024,"authors":[{"name":"Min Lee"}],"externalIds":{"DOI":"10.1/pub","ArXiv":"2401.00001"}}]}`,
			resolve: resolveDOIViaSemanticScholar,
			want:    enrichOutcomeGuarded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			withBase(t, tc.base, srv.URL)
			got, err := tc.resolve(context.Background(), testEnrichSession(http.DefaultClient), preprint)
			if err != nil || got.Outcome != tc.want {
				t.Fatalf("match = %+v err = %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestEnrichFamiliesAgree(t *testing.T) {
	family := func(s string) enrichPerson { return enrichPerson{family: s} }
	display := func(s string) enrichPerson { return enrichPerson{display: s} }
	cases := []struct {
		name         string
		item, cand   enrichPerson
		known, agree bool
	}{
		{"same family", family("Li"), family("Li"), true, true},
		{"family is a given name of the display name", family("Li"), display("Li Wang"), true, false},
		{"family is the last word of the display name", family("Wang"), display("Li Wang"), true, true},
		{"family before a comma", family("Wang"), display("Wang, Li"), true, true},
		{"given name before a comma", family("Li"), display("Wang, Li"), true, false},
		{"structured families compare whole", family("Smith-Jones"), family("Smith"), true, false},
		{"hyphen and space variants of one compound", family("García-Márquez"), family("Garcia Marquez"), true, true},
		{"compound at the end of a display name", family("García Márquez"), display("Gabriel Garcia-Marquez"), true, true},
		{"particles on one side only", family("van Beethoven"), family("Beethoven"), true, true},
		{"one-letter family is no evidence", family("W"), display("Li W"), false, false},
		{"item display name against a structured family", display("Ashish Vaswani"), family("Vaswani"), true, true},
		{"missing name is no evidence", family("Li"), enrichPerson{}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			known, agree := enrichFamiliesAgree(tc.item, tc.cand)
			if known != tc.known || agree != tc.agree {
				t.Fatalf("known=%v agree=%v, want known=%v agree=%v", known, agree, tc.known, tc.agree)
			}
		})
	}
}

// A preprint takes a DOI only on positive evidence that the candidate is a
// preprint; an unknown type is not enough.
func TestEnrichPreprintNeedsPositiveEvidence(t *testing.T) {
	item := map[string]any{"itemType": "preprint", "title": "Shared Title", "date": "2024"}
	for _, tc := range []struct {
		name string
		c    enrichCandidate
		want string
	}{
		{"unknown type, publisher DOI", enrichCandidate{DOI: "10.1234/pub", Title: "Shared Title"}, enrichOutcomeGuarded},
		{"unknown type, bioRxiv DOI", enrichCandidate{DOI: "10.1101/2024.01.01.000001", Title: "Shared Title"}, enrichOutcomeResolved},
		{"posted-content type", enrichCandidate{DOI: "10.1234/pp", Title: "Shared Title", WorkType: enrichWorkPreprint}, enrichOutcomeResolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchEnrichCandidates(item, "OpenAlex", []enrichCandidate{tc.c}, enrichMatchGuarded); got.Outcome != tc.want {
				t.Fatalf("match = %+v, want %s", got, tc.want)
			}
		})
	}
}

// A DOI that CrossRef's evidence rejected stays rejected when OpenAlex
// returns it with no type at all.
func TestItemsEnrichRefusalSurvivesProviderFallback(t *testing.T) {
	withBase(t, &enrichCrossRefBase, publishedVersionServer(t).URL)
	openAlex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"doi":"https://doi.org/` + enrichPublishedDOI + `","title":"Shared Title of a Paper","type":"article","publication_year":2026}]}`))
	}))
	t.Cleanup(openAlex.Close)
	withBase(t, &enrichOpenAlexBase, openAlex.URL)
	seedEnrichPreprint(t)

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-doi", "--no-semantic-scholar")
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Plan.Operations) != 0 {
		t.Fatalf("plan = %+v, want the rejected DOI kept out", env.Plan.Operations)
	}
	if o := decodeEnrichOutcomes(t, journal)["PREP2345"]; o.Outcome != enrichOutcomeGuarded || o.CandidateDOI != enrichPublishedDOI {
		t.Fatalf("outcome = %+v, want guarded on the rejected DOI", o)
	}
}

func TestEnrichDOIDecisionAcrossProviders(t *testing.T) {
	ambiguous := enrichDOIMatch{Provider: "CrossRef", Outcome: enrichOutcomeAmbiguous, Passing: []enrichPassing{{DOI: "10.1/a"}, {DOI: "10.1/b"}}}
	t.Run("ambiguity is not overridden by a weak answer", func(t *testing.T) {
		d := newEnrichDOIDecision(enrichMatchGuarded)
		if doi := d.consider(ambiguous); doi != "" {
			t.Fatalf("accepted %q from an ambiguous answer", doi)
		}
		if doi := d.consider(enrichDOIMatch{Provider: "OpenAlex", DOI: "10.1/a", Passing: []enrichPassing{{DOI: "10.1/a"}}}); doi != "" {
			t.Fatalf("accepted %q without positive evidence", doi)
		}
		if doi := d.consider(enrichDOIMatch{Provider: "Semantic Scholar", DOI: "10.1/c", Passing: []enrichPassing{{DOI: "10.1/c", full: true}}}); doi != "" {
			t.Fatalf("accepted %q, which is not one of the competing DOIs", doi)
		}
		if r := d.refusal(); r == nil || r.Outcome != enrichOutcomeAmbiguous {
			t.Fatalf("refusal = %+v, want ambiguous", r)
		}
	})
	t.Run("full evidence for a competing DOI resolves it", func(t *testing.T) {
		d := newEnrichDOIDecision(enrichMatchGuarded)
		d.consider(ambiguous)
		if doi := d.consider(enrichDOIMatch{Provider: "OpenAlex", DOI: "10.1/b", Passing: []enrichPassing{{DOI: "10.1/B", full: true}}}); doi != "10.1/B" {
			t.Fatalf("accepted %q, want the confirmed competing DOI", doi)
		}
	})
	t.Run("a rejected DOI is never accepted later", func(t *testing.T) {
		d := newEnrichDOIDecision(enrichMatchGuarded)
		d.consider(enrichDOIMatch{Provider: "CrossRef", Outcome: enrichOutcomeGuarded, CandidateDOI: "10.1/x", Reason: "CrossRef candidate 10.1/x has this title but it is the published version", Rejected: map[string]string{"10.1/x": "CrossRef candidate 10.1/x has this title but it is the published version"}})
		if doi := d.consider(enrichDOIMatch{Provider: "OpenAlex", DOI: "10.1/X", Passing: []enrichPassing{{DOI: "10.1/X", full: true}}}); doi != "" {
			t.Fatalf("accepted %q after CrossRef rejected it", doi)
		}
		if r := d.refusal(); r == nil || r.Outcome != enrichOutcomeGuarded || !strings.Contains(r.Reason, "published version") {
			t.Fatalf("refusal = %+v, want the earlier rejection reported", r)
		}
	})
}

// Preprint DOI forms: a registrant that shares its prefix with journals
// counts only on its preprint suffix form.
func TestEnrichPreprintDOIForms(t *testing.T) {
	for doi, want := range map[string]bool{
		"10.48550/arXiv.2401.00001":     true,
		"10.1101/2024.01.01.123456":     true,
		"10.1101/2024.01.01.123456v2":   true,
		"10.1101/123456":                true,
		"10.1101/gr.123456.111":         false, // Genome Research
		"10.1101/cshperspect.a012345":   false, // CSH Perspectives
		"10.31234/osf.io/abcde":         true,
		"10.22541/au.123456789.12345":   true,
		"10.22541/essoar.12345":         false,
		"10.2139/ssrn.1234567":          true,
		"10.2139/other.1":               false,
		"10.1234/journal.2024.01.01.12": false,
	} {
		if got := enrichIsPreprintDOI(doi); got != want {
			t.Errorf("%s: preprint form = %v, want %v", doi, got, want)
		}
	}
}

// A Cold Spring Harbor journal DOI is not preprint evidence, and a bioRxiv
// DOI is a preprint even when the provider calls it a journal article.
func TestEnrichSharedPrefixNeedsTheSuffixForm(t *testing.T) {
	preprint := map[string]any{"itemType": "preprint", "title": "Shared Title", "date": "2024"}
	if got := matchEnrichCandidates(preprint, "OpenAlex", []enrichCandidate{{DOI: "10.1101/gr.123456.111", Title: "Shared Title"}}, enrichMatchGuarded); got.Outcome != enrichOutcomeGuarded {
		t.Fatalf("preprint item, CSH journal DOI without a type: %+v, want guarded", got)
	}
	article := map[string]any{"itemType": "journalArticle", "title": "Shared Title", "date": "2024"}
	if got := matchEnrichCandidates(article, "OpenAlex", []enrichCandidate{{DOI: "10.1101/2024.01.01.123456", Title: "Shared Title", WorkType: enrichWorkJournal}}, enrichMatchGuarded); got.Outcome != enrichOutcomeGuarded || !strings.Contains(got.Reason, "is a preprint") {
		t.Fatalf("journal item, bioRxiv DOI typed as an article: %+v, want guarded as a preprint", got)
	}
}

// A one-character structured family name is a name; only a one-character
// word inside a display name is an initial.
func TestEnrichOneCharacterFamilyNamesAreEvidence(t *testing.T) {
	family := func(s string) enrichPerson { return enrichPerson{family: s} }
	display := func(s string) enrichPerson { return enrichPerson{display: s} }
	for _, tc := range []struct {
		name         string
		item, cand   enrichPerson
		known, agree bool
	}{
		{"different one-character families", family("王"), family("李"), true, false},
		{"same one-character family", family("王"), family("王"), true, true},
		{"Han display name starting with the family", family("王"), display("王小明"), true, true},
		{"Han display name of another family", family("李"), display("王小明"), true, false},
		{"one-letter Latin family against a structured one", family("W"), family("X"), true, false},
		{"initial at the end of a display name", family("W"), display("Li W"), false, false},
	} {
		known, agree := enrichFamiliesAgree(tc.item, tc.cand)
		if known != tc.known || agree != tc.agree {
			t.Errorf("%s: known=%v agree=%v, want known=%v agree=%v", tc.name, known, agree, tc.known, tc.agree)
		}
	}
	item := map[string]any{"itemType": "journalArticle", "title": "A Study", "date": "2020", "creators": []any{map[string]any{"lastName": "王"}}}
	if got := matchEnrichCandidates(item, "CrossRef", []enrichCandidate{{DOI: "10.1/x", Title: "A Study", Family: "李", Year: 2020, WorkType: enrichWorkJournal}}, enrichMatchGuarded); got.Outcome != enrichOutcomeGuarded {
		t.Fatalf("wrong one-character author: %+v, want guarded", got)
	}
}

// A family name that is also a particle word is still a family name: it must
// not switch the name guard off or vanish from the end of a display name.
func TestEnrichParticleWordFamilyNamesAreEvidence(t *testing.T) {
	family := func(s string) enrichPerson { return enrichPerson{family: s} }
	display := func(s string) enrichPerson { return enrichPerson{display: s} }
	for _, tc := range []struct {
		name       string
		item, cand enrichPerson
	}{
		{"Du against Smith", family("Du"), family("Smith")},
		{"Le against a display name", family("Le"), display("John Smith")},
		{"Smith against Da", family("Smith"), family("Da")},
		{"display name ending in Le", family("Nguyen"), display("Nguyen Le")},
	} {
		if known, agree := enrichFamiliesAgree(tc.item, tc.cand); !known || agree {
			t.Errorf("%s: known=%v agree=%v, want a disagreement", tc.name, known, agree)
		}
	}
}

// Two single-field names compare in full, by compatible initials or by
// acronym, not by their last word alone.
func TestEnrichSingleFieldNamesCompareInFull(t *testing.T) {
	for _, tc := range []struct {
		item, cand string
		agree      bool
	}{
		{"World Health Organization", "World Meteorological Organization", false},
		{"Jane Smith", "John Smith", false},
		{"World Health Organization", "World Health Organization", true},
		{"WHO", "World Health Organization", true},
		{"National Institutes of Health", "NIH", true},
		{"J. Smith", "John Smith", true},
		{"Smith, John", "J Smith", true},
		{"Smith, JA", "John A. Smith", true},
		{"JA Smith", "J. A. Smith", true},
		{"Wang, Xiaoming", "Xiao-Ming Wang", true},
		{"The World Bank", "World Bank", true},
		{"US Environmental Protection Agency", "U.S. Environmental Protection Agency", true},
		{"John Smith", "A. John Smith", true},
		{"John A. Smith", "John Smith", true},
		{"Wang, Li", "Lei Wang", false},
	} {
		known, agree := enrichFamiliesAgree(enrichPerson{display: tc.item}, enrichPerson{display: tc.cand})
		if !known || agree != tc.agree {
			t.Errorf("%q vs %q: known=%v agree=%v, want agree=%v", tc.item, tc.cand, known, agree, tc.agree)
		}
	}
}

// Markup, entities and decomposed letters in either title are not part of the
// title.
func TestEnrichTitleKeyIgnoresMarkupEntitiesAndNormalisation(t *testing.T) {
	for _, tc := range []struct{ item, provider string }{
		{"Wing genes in Drosophila", "Wing genes in <i>Drosophila</i>"},
		{"Food & health", "Food &amp; health"},
		{"E\u0301tude of rivers", "\u00c9tude of rivers"},
	} {
		for _, mode := range []string{enrichMatchGuarded, enrichMatchTitle} {
			got := matchEnrichCandidates(map[string]any{"itemType": "journalArticle", "title": tc.item}, "CrossRef", []enrichCandidate{{DOI: "10.1/x", Title: tc.provider}}, mode)
			if got.DOI != "10.1/x" {
				t.Errorf("%s: %q vs %q = %+v, want a match", mode, tc.item, tc.provider, got)
			}
		}
	}
}

// The wire form of an OpenAlex filter follows its documentation: the URL
// encodes a comma once, a search value keeps it as text unless a filter name
// follows at once, and another value holding one is quoted.
func TestOpenAlexFilterWireForm(t *testing.T) {
	var mu sync.Mutex
	var raw []string
	var filters []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		raw, filters = append(raw, r.URL.RawQuery), append(filters, r.URL.Query().Get("filter"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	s := testEnrichSession(http.DefaultClient)
	for _, title := range []string{"Music, culture", "Sets,type:book"} {
		if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": title}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := lookupOpenAlexWork(context.Background(), s, "10.5/A,1", "", "abstract", func(openAlexWork) bool { return true }); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"title.search:Music, culture", "title.search:Sets, type:book", `doi:"10.5/a,1"`}
	if !slices.Equal(filters, want) {
		t.Fatalf("filters = %q, want %q", filters, want)
	}
	for _, q := range raw {
		if strings.Contains(q, "%25") {
			t.Fatalf("raw query %q encodes a percent sign: a value was escaped twice", q)
		}
	}
}

func TestEnrichMatchReadsSubtitlesAndTranslations(t *testing.T) {
	works := []crossRefWork{{DOI: "10.1/a", Title: []string{"Deep Learning", "Apprentissage profond"}, Subtitle: []string{"Foundations and Applications"}}}
	for title, want := range map[string]bool{
		"Deep Learning: Foundations and Applications": true,
		"Deep Learning":         true,
		"Apprentissage profond": true,
		"Deep Learning Basics":  false,
	} {
		got := matchEnrichCandidates(map[string]any{"itemType": "book", "title": title}, "CrossRef", crossRefCandidates(works), enrichMatchTitle)
		if (got.DOI != "") != want {
			t.Errorf("%q = %+v, want match %v", title, got, want)
		}
	}
	if item := crossRefItemFromWork(works[0], "10.1/a"); item["title"] != "Deep Learning: Foundations and Applications" {
		t.Errorf("imported title = %q, want it with its subtitle", item["title"])
	}
	if got := joinSubtitle("Deep Learning: Foundations", "Foundations"); got != "Deep Learning: Foundations" {
		t.Errorf("repeated subtitle = %q", got)
	}
}

func TestEnrichFamiliesAgreeOnSuffixes(t *testing.T) {
	for _, tc := range []struct {
		item, cand   enrichPerson
		known, agree bool
	}{
		{enrichPerson{family: "Smith, Jr."}, enrichPerson{family: "Smith"}, true, true},
		{enrichPerson{family: "Smith"}, enrichPerson{display: "John Smith Jr."}, true, true},
		{enrichPerson{family: "Jones, Jr."}, enrichPerson{family: "Smith"}, true, false},
		{enrichPerson{family: "Smith"}, enrichPerson{display: "John Smith, Jr."}, true, true},
		{enrichPerson{display: "John Smith, Jr."}, enrichPerson{display: "John Smith"}, true, true},
		{enrichPerson{display: "Smith, Jr."}, enrichPerson{family: "Smith"}, true, true},
	} {
		if known, agree := enrichFamiliesAgree(tc.item, tc.cand); known != tc.known || agree != tc.agree {
			t.Errorf("%+v and %+v = %v, %v; want %v, %v", tc.item, tc.cand, known, agree, tc.known, tc.agree)
		}
	}
}

func TestEnrichSearchTextAvoidsQuerySyntax(t *testing.T) {
	if got := semanticScholarQuery("BERT: Pre-training – a study"); got != "BERT: Pre training   a study" {
		t.Errorf("Semantic Scholar query = %q", got)
	}
	if got := openAlexTitleFilter("WHY PATIENTS DO NOT TAKE A|B NOTES"); got != "title.search:WHY PATIENTS DO not TAKE A B NOTES" {
		t.Errorf("OpenAlex filter = %q", got)
	}
	if normalizeTitleForMatch("The &lt;i&gt;Drosophila&lt;/i&gt; genome") != normalizeTitleForMatch("The Drosophila genome") {
		t.Error("escaped markup hides a title match")
	}
	if !enrichIsPreprintDOI("10.64898/2025.12.01.123456") {
		t.Error("10.64898 is not taken for a preprint DOI")
	}
}

// OpenAlex answers a slow search with HTTP 200 and part of the results.
func TestResolveDOIViaOpenAlexReportsATimedOutSearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"meta":{"timed_out":true},"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	if _, err := resolveDOIViaOpenAlex(context.Background(), testEnrichSession(srv.Client()), map[string]any{"title": "Slow"}, ""); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("err = %v, want an incomplete answer", err)
	}
}
