// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `items get` returns a single JSON object; the prior []json.RawMessage
// unmarshal always failed and reported "0 results". countResultItems must
// count an object as one result and an array by length.

package cli

import "testing"

func TestItemsGetRejectsMissingOrAmbiguousItemPayload(t *testing.T) {
	rootflagsIsolate(t)
	for _, body := range []string{`null`, `[]`, `[null]`, `[{"key":"A"},{"key":"B"}]`} {
		out, err := runMalformedBodyCommand(t, "live", body, "items get", "A")
		if ExitCode(err) != 5 || out != "" {
			t.Errorf("items get returned %q, %v for %s; want API error with no result", out, err, body)
		}
	}
}

func TestItemsGetRefusesAmbiguousResponseBeforeCaching(t *testing.T) {
	rootflagsIsolate(t)
	seedLocalParityDB(t, "items", identityObject("KEPT2345", 1, 1))
	body := "[" + identityObject("ABCD2345", 2, 1) + "," + identityObject("OTHR2345", 2, 1) + "]"
	out, err := runMalformedBodyCommand(t, "auto", body, "items get", "ABCD2345")
	if ExitCode(err) != 5 || out != "" {
		t.Fatalf("items get returned %q, %v; want an API error without output", out, err)
	}
	keys := identityMirrorKeys(t, helpersTestDefaultDBPath(t, "zotio"), "items")
	if len(keys) != 1 || keys[0] != "KEPT2345" {
		t.Fatalf("mirror keys = %v; a rejected response must not add items", keys)
	}
}

func TestCountResultItems(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"single object", `{"key":"ABC","data":{}}`, 1},
		{"array of two", `[{"key":"A"},{"key":"B"}]`, 2},
		{"empty array", `[]`, 0},
		{"leading whitespace object", "  \n\t{}", 1},
		{"empty body", ``, 0},
		{"scalar", `42`, 0},
	}
	for _, c := range cases {
		if got := countResultItems([]byte(c.in)); got != c.want {
			t.Errorf("%s: countResultItems(%q) = %d, want %d", c.name, c.in, got, c.want)
		}
	}
}
