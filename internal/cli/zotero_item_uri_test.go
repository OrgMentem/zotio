// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "testing"

func TestZoteroItemRefInComparesTheLibrary(t *testing.T) {
	cases := []struct {
		name, uri, current string
		want               bool
	}{
		{"unknown personal ID accepts any personal URI", "http://zotero.org/users/123/items/ABCD2345", "users/0", true},
		{"unknown personal ID refuses a group", "http://zotero.org/groups/12/items/ABCD2345", "users/0", false},
		{"unknown personal ID refuses a never-synced alias", "http://zotero.org/users/local/abcd1234/items/ABCD2345", "users/0", false},
		{"known personal ID", "http://zotero.org/users/22893465/items/ABCD2345", "users/22893465", true},
		{"known personal ID refuses another person", "http://zotero.org/users/5847066/items/ABCD2345", "users/22893465", false},
		{"known personal ID refuses the desktop alias", "http://zotero.org/users/0/items/ABCD2345", "users/22893465", false},
		{"known personal ID refuses a never-synced alias", "http://zotero.org/users/local/abcd1234/items/ABCD2345", "users/22893465", false},
		{"zero-padded group", "http://zotero.org/groups/012/items/ABCD2345", "groups/12", true},
		{"other group", "http://zotero.org/groups/13/items/ABCD2345", "groups/12", false},
		{"group refuses personal", "http://zotero.org/users/12/items/ABCD2345", "groups/12", false},
		{"no current library", "http://zotero.org/users/123/items/ABCD2345", "", false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ref, ok := parseZoteroItemURI(tt.uri)
			if !ok {
				t.Fatalf("parseZoteroItemURI(%q) failed", tt.uri)
			}
			if got := ref.In(tt.current); got != tt.want {
				t.Fatalf("%#v.In(%q) = %v, want %v", ref, tt.current, got, tt.want)
			}
		})
	}
}

func TestParseZoteroItemURIFormsAreOptIn(t *testing.T) {
	if ref, ok := parseZoteroItemURIForms("https://www.zotero.org/groups/12/items/ABCD2345", zoteroURIWWWHost); !ok || ref != (zoteroItemRef{"groups/12", "ABCD2345"}) {
		t.Fatalf("www host with its form = %#v, %v", ref, ok)
	}
	if ref, ok := parseZoteroItemURIForms("http://zotero.org/users/7/publications/items/ABCD2345", zoteroURIPublications); !ok || ref != (zoteroItemRef{"users/7", "ABCD2345"}) {
		t.Fatalf("publications with its form = %#v, %v", ref, ok)
	}
	if got := itemRelationLibrary(nil, "077"); got != "groups/77" {
		t.Fatalf("itemRelationLibrary(nil, 077) = %q, want groups/77", got)
	}
	if got := itemRelationLibrary(nil, "not-a-group"); got != "" {
		t.Fatalf("itemRelationLibrary(nil, not-a-group) = %q, want no library", got)
	}
}
