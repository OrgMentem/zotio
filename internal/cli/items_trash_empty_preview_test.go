// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

// newTrashPreviewPlane serves fixed GET bodies by path below /items/, records
// every GET and counts deletes. A path without a body answers 403.
func newTrashPreviewPlane(t *testing.T, bodies map[string]string) (gets *[]string, deletes *int) {
	t.Helper()
	gets, deletes = new([]string), new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			*deletes++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/users/0/items/")
		*gets = append(*gets, path)
		if strings.HasSuffix(path, "/children") && r.URL.Query().Get("includeTrashed") != "1" {
			t.Errorf("GET %s does not ask for trashed children", path)
		}
		body, ok := bodies[path]
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return gets, deletes
}

const (
	trashPreviewParent = `{"key":"PARENTA2","version":3,"meta":{"numChildren":2},"data":{"key":"PARENTA2","version":3,"itemType":"book","title":"Synthetic Book","dateModified":"2020-01-02T00:00:00Z","deleted":1}}`
	trashPreviewLone   = `{"key":"LONEAAA2","version":4,"meta":{"numChildren":0},"data":{"key":"LONEAAA2","version":4,"itemType":"report","title":"Lone Report","dateModified":"2020-01-01T00:00:00Z","deleted":1}}`
	// Neither child is in the trash.
	trashPreviewChildren = `[{"key":"ATTACHA2","version":1,"meta":{"numChildren":1},"data":{"key":"ATTACHA2","itemType":"attachment","linkMode":"imported_file","contentType":"application/pdf","parentItem":"PARENTA2"}},` +
		`{"key":"NTEAAAA2","version":1,"meta":{"numChildren":0},"data":{"key":"NTEAAAA2","itemType":"note","parentItem":"PARENTA2"}}]`
	trashPreviewAnnotations = `[{"key":"ANNOTAA2","version":1,"data":{"key":"ANNOTAA2","itemType":"annotation","parentItem":"ATTACHA2"}}]`
)

func trashPreviewBodies() map[string]string {
	return map[string]string{
		"trash":             "[" + trashPreviewParent + "," + trashPreviewLone + "]",
		"PARENTA2/children": trashPreviewChildren,
		"ATTACHA2/children": trashPreviewAnnotations,
	}
}

func planRemoves(op mutation.Op) map[string]any {
	fields := map[string]any{}
	for _, change := range op.Changes {
		fields[change.Field] = change.Remove
	}
	return fields
}

func requireRemoves(t *testing.T, op mutation.Op, title, itemType, modified string, children float64) {
	t.Helper()
	if len(op.Changes) == 0 || op.Changes[0].Field != "deleted" || op.Changes[0].Add != true {
		t.Fatalf("%s changes = %+v, want the deleted change first", op.Key, op.Changes)
	}
	got := planRemoves(op)
	if got["title"] != title || got["item_type"] != itemType || got["date_modified"] != modified || got["children"] != children {
		t.Fatalf("%s fields = %v, want %q %s %s children=%v", op.Key, got, title, itemType, modified, children)
	}
}

func TestItemsTrashEmptyPlanNamesWhatItDestroys(t *testing.T) {
	gets, deletes := newTrashPreviewPlane(t, trashPreviewBodies())
	// Two selected items pass a cap of two although five items are destroyed.
	cmd := newItemsTrashEmptyCmd(&rootFlags{asJSON: true, allowDestructive: true, maxChanges: 2})
	env, err := runKeyed(t, cmd, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Plan.Operations) != 2 {
		t.Fatalf("plan = %+v, want two operations", env.Plan)
	}
	requireRemoves(t, env.Plan.Operations[0], "Synthetic Book", "book", "2020-01-02T00:00:00Z", 3)
	requireRemoves(t, env.Plan.Operations[1], "Lone Report", "report", "2020-01-01T00:00:00Z", 0)
	stderr := cmd.ErrOrStderr().(*bytes.Buffer).String()
	for _, want := range []string{"2 trashed item(s) selected for permanent deletion\n", "3 child item(s) outside this selection will be destroyed with them\n"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
	}
	// An item the server counted as childless costs no request.
	if got := strings.Join(*gets, " "); got != "trash PARENTA2/children ATTACHA2/children" {
		t.Errorf("GETs = %s", got)
	}
	if *deletes != 0 {
		t.Errorf("preview sent %d deletes", *deletes)
	}
}

// A trashed child in the listing disproves a zero count on its parent, and a
// child with its own delete is not reported as outside the selection.
func TestItemsTrashEmptyCountsTrashedChildren(t *testing.T) {
	child := `{"key":"NTEAAAA2","version":5,"meta":{"numChildren":0},"data":{"key":"NTEAAAA2","version":5,"itemType":"note","parentItem":"PARENTA2","dateModified":"2020-01-01T00:00:00Z","deleted":1}}`
	bodies := map[string]string{
		"trash":             "[" + strings.Replace(trashPreviewParent, `"numChildren":2`, `"numChildren":0`, 1) + "," + child + "]",
		"PARENTA2/children": "[" + child + "]",
	}
	for name, tc := range map[string]struct {
		keys    string
		outside bool
	}{
		"both selected": {"PARENTA2\nNTEAAAA2\n", false},
		"parent only":   {"PARENTA2\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			newTrashPreviewPlane(t, bodies)
			cmd := newItemsTrashEmptyCmd(&rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1})
			env, err := runKeyed(t, cmd, tc.keys, "--keys-from", "-")
			if err != nil {
				t.Fatal(err)
			}
			parent := env.Plan.Operations[len(env.Plan.Operations)-1]
			requireRemoves(t, parent, "Synthetic Book", "book", "2020-01-02T00:00:00Z", 1)
			stderr := cmd.ErrOrStderr().(*bytes.Buffer).String()
			if got := strings.Contains(stderr, "outside this selection"); got != tc.outside {
				t.Fatalf("stderr = %q, want outside note = %v", stderr, tc.outside)
			}
		})
	}
}

// A count that cannot be read stops the run before any delete.
func TestItemsTrashEmptyStopsWhenChildrenAreUnreadable(t *testing.T) {
	bodies := trashPreviewBodies()
	delete(bodies, "PARENTA2/children")
	_, deletes := newTrashPreviewPlane(t, bodies)
	_, err := runKeyed(t, newItemsTrashEmptyCmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}), "")
	if err == nil || !strings.Contains(err.Error(), "counting children of PARENTA2") || *deletes != 0 {
		t.Fatalf("err = %v, deletes = %d; want a counting error and no delete", err, *deletes)
	}
}

func TestPrintTrashDeletePreview(t *testing.T) {
	op := mutation.Op{Key: "PARENTA2", Changes: []mutation.Change{
		{Field: "deleted", Add: true},
		{Field: "title", Remove: "A \x1b[31mtitle"},
		{Field: "item_type", Remove: "book"},
		{Field: "date_modified", Remove: "2020-01-02T00:00:00Z"},
		{Field: "children", Remove: 3},
	}}
	var out bytes.Buffer
	printTrashDeletePreview(&out, []mutation.Op{op})
	if got, want := out.String(), `Delete book PARENTA2: "A \x1b[31mtitle", modified 2020-01-02T00:00:00Z, child items destroyed: 3`+"\n"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}

	out.Reset()
	printTrashDeletePreview(&out, []mutation.Op{{Key: "trash"}})
	if out.Len() != 0 {
		t.Errorf("no-op printed %q", out.String())
	}

	many := make([]mutation.Op, 52)
	for i := range many {
		many[i] = op
	}
	out.Reset()
	printTrashDeletePreview(&out, many)
	if lines := strings.Count(out.String(), "\n"); lines != 51 || !strings.Contains(out.String(), "… 2 more") {
		t.Errorf("printed %d lines, want 50 and a remainder line", lines)
	}
}
