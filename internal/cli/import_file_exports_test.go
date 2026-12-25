// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"slices"
	"testing"
)

// The forms that Mendeley and EndNote write into BibTeX fields.
func TestImportBibTeXReadsMendeleyAndEndNoteFields(t *testing.T) {
	items, err := parseImportFileItems(`@article{a, title = {T}, doi = {10.1/a{\_}b{\#}c}, url = {https://example.org/view?a=1{\&}b=2{\%}20c}}
@article{b, title = {T}, url = {http://a.example/1
   http://b.example/2}, keywords = {Neural networks
   Deep learning
   Vision}}
@article{c, title = {T}, url = {{http://a.example/long-
   path}}, keywords = {Deep
   learning, Vision}}
`, "bibtex", "", io.Discard)
	if err != nil || len(items) != 3 {
		t.Fatalf("items = %v, err = %v", items, err)
	}
	for i, want := range []struct {
		url, extra string
		tags       []string
	}{
		{url: "https://example.org/view?a=1&b=2%20c"},
		{url: "http://a.example/1", extra: "URL: http://b.example/2", tags: []string{"Neural networks", "Deep learning", "Vision"}},
		{url: "http://a.example/long-path", tags: []string{"Deep learning", "Vision"}},
	} {
		var tags []string
		rows, _ := items[i]["tags"].([]map[string]any)
		for _, row := range rows {
			tags = append(tags, row["tag"].(string))
		}
		extra, _ := items[i]["extra"].(string)
		if items[i]["url"] != want.url || extra != want.extra || !slices.Equal(tags, want.tags) {
			t.Errorf("item %d = %v, want url %q, extra %q, tags %q", i+1, items[i], want.url, want.extra, want.tags)
		}
	}
	if items[0]["DOI"] != "10.1/a_b#c" {
		t.Errorf("DOI = %v, want the escapes decoded", items[0]["DOI"])
	}
}
