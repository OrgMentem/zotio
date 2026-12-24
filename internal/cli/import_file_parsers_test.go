// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

// assertItemsJSON compares parsed items with a JSON literal of the wanted items.
func assertItemsJSON(t *testing.T, got []map[string]any, want string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(raw, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("bad want %s: %v", want, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("items = %s\nwant    %s", raw, want)
	}
}

func TestParseBibTeXItemsDefects(t *testing.T) {
	for _, tc := range []struct{ name, bib, want, warn string }{
		{
			name: "string macros, concatenation and months",
			bib:  `@String(jn = "Nature")@article{a, journal = JN # " Letters", year = 2020, month = mar}`,
			want: `[{"itemType":"journalArticle","publicationTitle":"Nature Letters","date":"2020-03"}]`,
		},
		{
			name: "undefined macro omits the field",
			bib:  `@article{a, title={T}, journal = jn # " Letters"}`,
			want: `[{"itemType":"journalArticle","title":"T"}]`,
			warn: "undefined @string macro(s) were omitted: jn",
		},
		{
			name: "latex is decoded",
			bib:  `@article{a, title = {The {DNA} of G{\"o}del \& 50\% more: \emph{\'etude} --- $x_{1}$ \v{S} \c c \ss{} \textsuperscript{2}}, author = {M{\"u}ller, K.}, pages = {1--10}, doi = {10.1007/978-3\_x}, url = {http://a.example/b%20c\_d~e}}`,
			want: `[{"itemType":"journalArticle","title":"The DNA of Gödel & 50% more: étude — $x_{1}$ Š ç ß \\textsuperscript{2}","creators":[{"creatorType":"author","lastName":"Müller","firstName":"K."}],"pages":"1-10","DOI":"10.1007/978-3_x","url":"http://a.example/b%20c_d~e"}]`,
		},
		{
			name: "parentheses do not delimit",
			bib:  `@article{a, title = {1) First, 2) Second}, year={2000}}@article{b, title = {A smiley :( story}, journal={J}, year={2000}}`,
			want: `[{"itemType":"journalArticle","title":"1) First, 2) Second","date":"2000"},{"itemType":"journalArticle","title":"A smiley :( story","publicationTitle":"J","date":"2000"}]`,
		},
		{
			name: "parenthesised entry",
			bib:  `@article(a, title={Paren (x)}, year={2000})`,
			want: `[{"itemType":"journalArticle","title":"Paren (x)","date":"2000"}]`,
		},
		{
			name: "names",
			bib:  `@book{b, author = {Smith, Jr., John and Ludwig van Beethoven and John {van Dyke} and {van Gogh}, Vincent and Doe, Jane and others}}`,
			want: `[{"itemType":"book","creators":[{"creatorType":"author","lastName":"Smith, Jr.","firstName":"John"},{"creatorType":"author","lastName":"van Beethoven","firstName":"Ludwig"},{"creatorType":"author","lastName":"van Dyke","firstName":"John"},{"creatorType":"author","lastName":"van Gogh","firstName":"Vincent"},{"creatorType":"author","lastName":"Doe","firstName":"Jane"}]}]`,
			warn: `"others" was not imported`,
		},
		{
			name: "biblatex fields and unmapped names",
			bib:  `@book{b, editor={Doe, John}, date={2020-05-01}, journaltitle={JT}, publisher={P}, address={Town}, keywords={a, b}, note={N}, annote={x}, file={y}}`,
			want: `[{"itemType":"book","creators":[{"creatorType":"editor","lastName":"Doe","firstName":"John"}],"date":"2020-05-01","publisher":"P","place":"Town","tags":[{"tag":"a"},{"tag":"b"}],"extra":"Container: JT\nN"}]`,
			warn: "2 BibTeX field(s) not imported: annote, file",
		},
		{
			name: "values without a field go to extra",
			bib:  `@phdthesis{t, title={T}, school={MIT}, isbn={9781234567897}, doi={10.1/x}, eprint={2001.00001}, archiveprefix={arXiv}}@misc{m, title={D}, doi={10.1/y}, isbn={9781234567897}}`,
			want: `[{"itemType":"thesis","title":"T","university":"MIT","thesisType":"PhD thesis","DOI":"10.1/x","ISBN":"9781234567897","extra":"arXiv: 2001.00001"},{"itemType":"document","title":"D","DOI":"10.1/y","extra":"ISBN: 9781234567897"}]`,
		},
		{
			name: "text symbols and an unknown command in braces",
			bib:  `@article{a, title={Alzheimer{\textquoteright}s {\textless}i{\textgreater} {\foo}bar}}`,
			want: `[{"itemType":"journalArticle","title":"Alzheimer’s <i> {\\foo}bar"}]`,
		},
		{
			name: "one name and an organisation",
			bib:  `@book{a, author={Plato and {World Health Organization} and Madonna,}}`,
			want: `[{"itemType":"book","creators":[{"creatorType":"author","name":"Plato"},{"creatorType":"author","name":"World Health Organization"},{"creatorType":"author","name":"Madonna"}]}]`,
		},
		{
			name: "resolver address in the doi field",
			bib:  `@article{a, doi={https://doi.org/10.1000/a}}`,
			want: `[{"itemType":"journalArticle","DOI":"10.1000/a"}]`,
		},
		{
			name: "letters that end in a space byte",
			bib:  `@article{a, author={Carles Vilà and Per Åström and Jan Šíma}}`,
			want: `[{"itemType":"journalArticle","creators":[{"creatorType":"author","lastName":"Vilà","firstName":"Carles"},{"creatorType":"author","lastName":"Åström","firstName":"Per"},{"creatorType":"author","lastName":"Šíma","firstName":"Jan"}]}]`,
		},
		{
			name: "double braces around identifiers",
			bib:  `@article{a, title={{T}}, doi={{10.1021/ja00001}}, url={{https://a.example/x}}}`,
			want: `[{"itemType":"journalArticle","title":"T","DOI":"10.1021/ja00001","url":"https://a.example/x"}]`,
		},
		{
			name: "address inside howpublished",
			bib:  `@misc{a, howpublished={\url{https://example.org/x_y}}}@misc{b, howpublished={\url{https://example.org/x}, Accessed: 2020-01-30}}@misc{c, howpublished={https://example.org (accessed 2020)}}@misc{d, howpublished={Self-published}}`,
			want: `[{"itemType":"document","url":"https://example.org/x_y"},{"itemType":"document","url":"https://example.org/x","extra":"How Published: https://example.org/x, Accessed: 2020-01-30"},{"itemType":"document","url":"https://example.org","extra":"How Published: https://example.org (accessed 2020)"},{"itemType":"document","extra":"How Published: Self-published"}]`,
		},
		{
			name: "access date must be an ISO date",
			bib:  `@online{a, urldate={2020-03-12}}@online{b, urldate={12 March 2020}}`,
			want: `[{"itemType":"webpage","accessDate":"2020-03-12"},{"itemType":"webpage","extra":"Accessed: 12 March 2020"}]`,
		},
		{
			name: "a child with a year takes no date from its parent",
			bib:  `@inproceedings{c, year={2001}, crossref={p}}@proceedings{p, title={P}, date={2000-05}}`,
			want: `[{"itemType":"conferencePaper","proceedingsTitle":"P","date":"2001"},{"itemType":"book","title":"P","date":"2000-05"}]`,
		},
		{
			name: "entry types",
			bib:  `@techreport{r, institution={I}, number={7}}@online{o, url={http://a.example}}@software{s, author={Doe, A}, version={2}}@patent{p, number={US1}, author={Doe, A}, date={2001}}`,
			want: `[{"itemType":"report","institution":"I","reportNumber":"7"},{"itemType":"webpage","url":"http://a.example"},{"itemType":"computerProgram","creators":[{"creatorType":"programmer","lastName":"Doe","firstName":"A"}],"versionNumber":"2"},{"itemType":"patent","creators":[{"creatorType":"inventor","lastName":"Doe","firstName":"A"}],"patentNumber":"US1","issueDate":"2001"}]`,
		},
		{
			name: "crossref and xdata inheritance",
			bib:  `@inproceedings{c, title={Child}, crossref={P}, pages={1-2}}@proceedings{p, title={Proc}, year={1999}, publisher={Pub}, pages={1-900}, xdata={x}}@xdata{x, address={Town}}`,
			want: `[{"itemType":"conferencePaper","title":"Child","proceedingsTitle":"Proc","date":"1999","publisher":"Pub","place":"Town","pages":"1-2"},{"itemType":"book","title":"Proc","date":"1999","publisher":"Pub","place":"Town","extra":"Pages: 1-900"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn strings.Builder
			items, err := parseBibTeXItems(tc.bib, "", &warn)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			assertItemsJSON(t, items, tc.want)
			if !strings.Contains(warn.String(), tc.warn) || tc.warn == "" && warn.Len() != 0 {
				t.Fatalf("warnings = %q, want %q", warn.String(), tc.warn)
			}
			if got := countImportFileRecords(tc.bib, "bibtex"); got != len(items) {
				t.Fatalf("countImportFileRecords = %d, parser has %d", got, len(items))
			}
		})
	}
}

func TestParseBibTeXItemsRefusesMissingComma(t *testing.T) {
	_, err := parseBibTeXItems("\n@article{key1, title={A} year={2000}}", "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), `@article "key1" (line 2): missing comma after field "title"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRISItemsDefects(t *testing.T) {
	for _, tc := range []struct{ name, ris, want, warn string }{
		{
			name: "citation tags",
			ris:  "TY  - JOUR\nTI  - T\nVL  - 12\nIS  - 3\nSP  - 100\nEP  - 110\nSN  - 1234-5678\nPB  - P\nPY  - 2020\nDA  - 2020/03/15/\nA2  - Ed, A\nKW  - k\nN1  - note\nZZ  - 1\nC1  - 2\nER  -",
			want: `[{"itemType":"journalArticle","title":"T","volume":"12","issue":"3","pages":"100-110","ISSN":"1234-5678","publisher":"P","date":"2020-03-15","creators":[{"creatorType":"editor","lastName":"Ed","firstName":"A"}],"tags":[{"tag":"k"}],"extra":"note"}]`,
			warn: "2 RIS tag(s) not imported: C1, ZZ",
		},
		{
			name: "wrapped lines that look like tags",
			ris:  "TY  - JOUR\nTI  - Stability of\nAU-rich elements in\nmRNA\nAB  - We study\nEr-doped fiber lasers and\nmore.\nDO  - 10.1/x\nPY  - 2020\nER  -",
			want: `[{"itemType":"journalArticle","title":"Stability of AU-rich elements in mRNA","abstractNote":"We study Er-doped fiber lasers and more.","DOI":"10.1/x","date":"2020"}]`,
		},
		{
			name: "EndNote keywords, short title and a bare ER",
			ris:  "TY  - JOUR\nTI  - Long: title\nST  - Long\nKW  - one\ntwo\nthree\nAB  - Text\nER\nTY  - JOUR\nTI  - Next\nER  -",
			want: `[{"itemType":"journalArticle","title":"Long: title","shortTitle":"Long","tags":[{"tag":"one"},{"tag":"two"},{"tag":"three"}],"abstractNote":"Text"},{"itemType":"journalArticle","title":"Next"}]`,
		},
		{
			name: "abbreviation does not replace the journal",
			ris:  "TY - JOUR\nT2  - Journal of Things\nJO  - J. Things\nJ2  - J. Th.\nER  -\nTY  - JOUR\nJA  - Only Abbr.\nER  -",
			want: `[{"itemType":"journalArticle","publicationTitle":"Journal of Things","journalAbbreviation":"J. Th."},{"itemType":"journalArticle","publicationTitle":"Only Abbr."}]`,
			warn: "not imported: JO",
		},
		{
			name: "types, suffix names and ISBN",
			ris:  "TY  - EBOOK\nAU  - Smith, John, Jr.\nSN  - 978-1-234-56789-7\nSP  - 300\nER  -\nTY  - PAT\nAU  - Doe, A\nER  -",
			want: `[{"itemType":"book","creators":[{"creatorType":"author","lastName":"Smith, Jr.","firstName":"John"}],"ISBN":"978-1-234-56789-7","numPages":"300"},{"itemType":"patent","creators":[{"creatorType":"inventor","lastName":"Doe","firstName":"A"}]}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn strings.Builder
			items, err := parseRISItems(tc.ris, "", &warn)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			assertItemsJSON(t, items, tc.want)
			if !strings.Contains(warn.String(), tc.warn) || tc.warn == "" && warn.Len() != 0 {
				t.Fatalf("warnings = %q, want %q", warn.String(), tc.warn)
			}
			if got := countImportFileRecords(tc.ris, "ris"); got != len(items) {
				t.Fatalf("countImportFileRecords = %d, parser has %d", got, len(items))
			}
		})
	}
}

// Small files built to expand: each must end in moments, refused or parsed.
func TestImportFileBoundsHostileText(t *testing.T) {
	var macros, xdata strings.Builder
	macros.WriteString(`@string{a0="xxxxxxxxxxxxxxxx"}`)
	for i := range 40 {
		fmt.Fprintf(&macros, "@string{a%d=a%d#a%d}\n", i+1, i, i)
	}
	xdata.WriteString(`@misc{r, title={T}, xdata={x0}}`)
	for i := range 40 {
		fmt.Fprintf(&xdata, "@xdata{x%d, xdata={x%d,x%d}}\n", i, i+1, i+1)
	}
	xdata.WriteString(`@xdata{x40, year={1999}}`)
	var commands strings.Builder
	commands.WriteString(`@string{a0="\a[\a[\a[\a[\a["}`)
	for i := range 20 {
		fmt.Fprintf(&commands, "@string{a%d=a%d#a%d}\n", i+1, i, i)
	}
	commands.WriteString("@misc{r, title=a20}")
	var wide strings.Builder
	wide.WriteString("@xdata{p")
	for i := range 20_000 {
		fmt.Fprintf(&wide, ",a%d=1", i)
	}
	fmt.Fprintf(&wide, "}@misc{r, xdata={%s}}", strings.Repeat("p,", 100_000))
	var tags strings.Builder
	for i := range 200_000 {
		fmt.Fprintf(&tags, "KW  - k%d\n", i)
	}
	long := strings.Repeat
	for _, tc := range []struct{ name, format, content, wantErr string }{
		{"macros that double", "bibtex", macros.String(), "expand to more than 64 MB"},
		{"parents named twice per level", "bibtex", xdata.String(), ""},
		{"a wide parent named often", "bibtex", wide.String(), "expand to more than 64 MB"},
		{"many tags", "ris", "TY  - JOUR\n" + tags.String() + "ER  -\n", ""},
		{"many notes", "ris", "TY  - JOUR\n" + long("N1  - a\n", 1_000_000) + "ER  -\n", ""},
		{"many wrapped lines", "ris", "TY  - JOUR\nAB  - x\n" + long("a\n", 1_000_000) + "ER  -\n", ""},
		{"accents in accents", "bibtex", "@misc{a, title={" + long(`\'`, 200_000) + "e}}", ""},
		{"accent groups in groups", "bibtex", "@misc{a, title={" + long(`\'{`, 100_000) + "e" + long("}", 100_000) + "}}", ""},
		{"unclosed arguments", "bibtex", "@misc{a, title={" + long(`\a[`, 100_000) + long(`\(`, 100_000) + "}}", ""},
		{"unclosed arguments in doubled macros", "bibtex", commands.String(), ""},
		{"spaces in a name", "bibtex", "@misc{a, author={A" + long(" ", 200_000) + "B}}", ""},
		{"braces around a doi", "bibtex", "@misc{a, doi={" + long("{", 100_000) + "10.1/a" + long("}", 100_000) + "}}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			items, err := parseImportFileItems(tc.content, tc.format, "", io.Discard)
			if tc.wantErr == "" && (err != nil || len(items) != 1) || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("items = %d, err = %v; want error %q", len(items), err, tc.wantErr)
			}
			if elapsed := time.Since(start); elapsed > 20*time.Second {
				t.Fatalf("parsing took %s", elapsed)
			}
		})
	}
}

// The work for shared parents grows with the records, not with the paths to them.
func TestBibTeXInheritanceResolvesEachRecordOnce(t *testing.T) {
	a := &bibTeXRecord{entryType: "xdata", fields: map[string]string{"year": "1999"}}
	b := &bibTeXRecord{entryType: "xdata", fields: map[string]string{"xdata": "a,a"}}
	c := &bibTeXRecord{entryType: "misc", fields: map[string]string{"xdata": "b,b,a", "crossref": "b"}}
	in := bibTeXInheritance{byKey: map[string]*bibTeXRecord{"a": a, "b": b, "c": c}, done: map[*bibTeXRecord]map[string]string{}, expansion: &bibTeXExpansion{limit: bibTeXMinExpansion}, warnings: &importWarnings{}}
	for range 2 {
		if fields, err := in.fields(c, 0); err != nil || fields["year"] != "1999" {
			t.Fatalf("fields = %v, err = %v", fields, err)
		}
	}
	used := in.expansion.used
	if _, err := in.fields(c, 0); err != nil || len(in.done) != 3 || used == 0 || in.expansion.used != used {
		t.Errorf("resolved %d records (err %v), counted %d and then %d; want 3 records and no more work", len(in.done), err, used, in.expansion.used)
	}
}

func TestParseRISItemsReadsBareCarriageReturns(t *testing.T) {
	ris := "TY  - JOUR\rTI  - One\rDO  - https://doi.org/10.1000/a\rER  - \rTY  - BOOK\rTI  - Two\rER  - \r"
	items, err := parseImportFileItems(ris, "ris", "", io.Discard)
	if err != nil || countImportFileRecords(ris, "ris") != 2 {
		t.Fatalf("records = %d, err = %v; want 2", countImportFileRecords(ris, "ris"), err)
	}
	assertItemsJSON(t, items, `[{"itemType":"journalArticle","title":"One","DOI":"10.1000/a"},{"itemType":"book","title":"Two"}]`)
}
