// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// gateSchemaServer serves a one-type schema whose per-type fields vary.
func gateSchemaServer(t *testing.T, version string, itemFields, bookFields []string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version != "" {
			w.Header().Set("Zotero-Schema-Version", version)
		}
		switch r.URL.Path {
		case "/itemTypes":
			writeSchemaRows(w, "itemType", []string{"book"})
		case "/itemFields":
			writeSchemaRows(w, "field", itemFields)
		case "/creatorFields":
			writeSchemaRows(w, "field", []string{"firstName"})
		case "/itemTypeFields":
			writeSchemaRows(w, "field", bookFields)
		case "/itemTypeCreatorTypes":
			writeSchemaRows(w, "creatorType", []string{"author"})
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestSchemaDriftFailOnDrift(t *testing.T) {
	both := []string{"title", "ISBN"}
	title := []string{"title"}
	for _, tc := range []struct {
		name         string
		baseVersion  string
		liveVersion  string
		captureDeep  bool
		itemFields   []string // live; the baseline has both
		bookFields   []string // live; the baseline has both
		args         []string
		wantExit     int // with --fail-on-drift; without it the run exits 0
		wantDrift    bool
		wantCompared string
		wantAdopted  bool
	}{
		{"same version", "100", "100", false, both, both, nil, 0, false, "global", false},
		{"same version deep", "100", "100", true, both, both, []string{"--deep"}, 0, false, "deep", false},
		{"global drift", "100", "101", false, title, both, nil, 11, true, "global", false},
		{"global drift without versions", "", "", false, title, both, nil, 11, true, "global", false},
		{"per-type drift not compared", "100", "101", true, both, title, nil, 9, false, "global", false},
		{"per-type drift compared", "100", "101", true, both, title, []string{"--deep"}, 11, true, "deep", false},
		{"version-only change compared deeply", "100", "101", true, both, both, []string{"--deep"}, 0, false, "deep", false},
		{"no versions", "", "", false, both, both, nil, 9, false, "global", false},
		{"no versions deep", "", "", true, both, both, []string{"--deep"}, 0, false, "deep", false},
		{"live version missing", "100", "", false, both, both, nil, 9, false, "global", false},
		{"shallow baseline read deeply", "100", "100", false, both, both, []string{"--deep"}, 11, true, "deep", false},
		{"update with drift", "100", "101", false, title, both, []string{"--update"}, 11, true, "global", false},
		{"update not compared", "100", "101", false, both, title, []string{"--update"}, 9, false, "global", false},
		{"update of a deep baseline", "100", "101", true, both, title, []string{"--update"}, 11, true, "deep", false},
		{"update without drift", "100", "101", true, both, both, []string{"--update"}, 0, false, "deep", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := filepath.Join(t.TempDir(), "baseline.json")
			var capture []string
			if tc.captureDeep {
				capture = []string{"--deep"}
			}
			if _, err := runSchemaDrift(t, gateSchemaServer(t, tc.baseVersion, both, both), baseline, true, capture...); err != nil {
				t.Fatalf("capture: %v", err)
			}
			before, err := os.ReadFile(baseline)
			if err != nil {
				t.Fatal(err)
			}
			live := gateSchemaServer(t, tc.liveVersion, tc.itemFields, tc.bookFields)

			out, err := runSchemaDrift(t, live, baseline, true, append([]string{"--fail-on-drift"}, tc.args...)...)
			got := 0
			if err != nil {
				got = ExitCode(err)
			}
			if got != tc.wantExit {
				t.Fatalf("exit = %d (%v), want %d; output=%s", got, err, tc.wantExit, out)
			}
			var res struct {
				Drift           bool    `json:"drift"`
				Updated         bool    `json:"baseline_updated"`
				Compared        *string `json:"compared"`
				BaselineVersion *string `json:"baseline_schema_version"`
				LiveVersion     string  `json:"zotero_schema_version"`
			}
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("the report must be printed before the gate fails: decode %q: %v", out, err)
			}
			if res.Compared == nil || *res.Compared != tc.wantCompared {
				t.Errorf("compared missing or wrong, want %q: %s", tc.wantCompared, out)
			}
			if res.BaselineVersion == nil || *res.BaselineVersion != tc.baseVersion || res.LiveVersion != tc.liveVersion {
				t.Errorf("versions wrong, want baseline %q live %q: %s", tc.baseVersion, tc.liveVersion, out)
			}
			if res.Drift != tc.wantDrift || res.Updated != tc.wantAdopted {
				t.Errorf("drift=%v updated=%v, want %v %v", res.Drift, res.Updated, tc.wantDrift, tc.wantAdopted)
			}
			after, err := os.ReadFile(baseline)
			if err != nil {
				t.Fatal(err)
			}
			if adopted := !bytes.Equal(before, after); adopted != tc.wantAdopted {
				t.Errorf("baseline rewritten = %v, want %v", adopted, tc.wantAdopted)
			}

			// Without the flag the exit code still does not depend on drift.
			if out, err := runSchemaDrift(t, live, baseline, true, tc.args...); err != nil {
				t.Errorf("without --fail-on-drift: %v; output=%s", err, out)
			}
		})
	}
}

func TestSchemaDriftGateDoesNotDiscardAChangedItemTypeList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	url := gateSchemaServer(t, "100", []string{"title"}, nil)
	if _, err := runSchemaDrift(t, url, path, true); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	live := versionedSchemaServer("100", []string{"book", "preprint"}, map[string]int{}, &mu)
	defer live.Close()
	out, err := runSchemaDrift(t, live.URL, path, true, "--fail-on-drift")
	if ExitCode(err) != 11 || !bytes.Contains([]byte(out), []byte("preprint")) {
		t.Fatalf("error = %v, output = %s; want exit 11 and the new item type", err, out)
	}
}

func TestSchemaDriftLocalSourceDoesNotContactZotero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected live request for %s", r.URL.Path)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "baseline.json")
	_, _, err := hsRunSchemaDrift(t, srv.URL, &rootFlags{dataSource: "local"}, "--baseline", path)
	if ExitCode(err) != 2 {
		t.Fatalf("--data-source local: %v, want exit 2", err)
	}
}

func TestSchemaDriftFailOnDriftRefusesMissingBaseline(t *testing.T) {
	url := gateSchemaServer(t, "100", []string{"title"}, []string{"title"})
	for _, extra := range [][]string{nil, {"--update"}} {
		dir := t.TempDir()
		out, err := runSchemaDrift(t, url, filepath.Join(dir, "baseline.json"), true, append([]string{"--fail-on-drift"}, extra...)...)
		if ExitCode(err) != 9 || out != "" {
			t.Errorf("args %v: exit = %d (%v), output %q; want 9 and no report", extra, ExitCode(err), err, out)
		}
		if entries := hsDirEntries(t, dir); len(entries) != 0 {
			t.Errorf("args %v: refusal wrote %v", extra, entries)
		}
	}
}

func TestSchemaDriftGateComparesTheSelectedLiveSchema(t *testing.T) {
	baseline := filepath.Join(t.TempDir(), "baseline.json")
	url := gateSchemaServer(t, "100", []string{"title"}, []string{"title"})
	db := filepath.Join(t.TempDir(), "schema.db")
	seedDeepSchemaCache(t, db, "100", map[string][]string{"book": {"title", "ISBN"}}, map[string][]string{"book": {"author"}})
	if _, err := runSchemaDrift(t, url, baseline, true, "--deep", "--db", db); err != nil {
		t.Fatal(err)
	}
	out, err := runSchemaDrift(t, url, baseline, true, "--deep", "--fail-on-drift")
	if ExitCode(err) != 11 || !bytes.Contains([]byte(out), []byte("ISBN")) {
		t.Fatalf("error = %v, output = %s; want exit 11 for ISBN missing live", err, out)
	}
}

func TestSchemaDriftGateRefusesIncompleteBaseline(t *testing.T) {
	url := gateSchemaServer(t, "100", []string{"title"}, []string{"title"})
	for _, body := range []string{
		`{"schema_version":"100","item_types":["book"]}`,
		`{"schema_version":"100","item_types":["book"],"item_fields":["title"],"creator_fields":["firstName"],"type_fields":{},"type_creators":{"book":["author"]}}`,
	} {
		path := filepath.Join(t.TempDir(), "baseline.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runSchemaDrift(t, url, path, true, "--deep", "--fail-on-drift", "--update")
		if ExitCode(err) != 9 || out != "" {
			t.Fatalf("error = %v, output = %s; want exit 9 and no comparison", err, out)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != body {
			t.Fatalf("incomplete baseline changed: %s (%v)", after, err)
		}
	}
}

func TestSchemaDriftFirstCaptureReportsNothingCompared(t *testing.T) {
	url := gateSchemaServer(t, "100", []string{"title"}, []string{"title"})
	out, err := runSchemaDrift(t, url, filepath.Join(t.TempDir(), "baseline.json"), true, "--deep")
	if err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	for _, key := range []string{"compared", "baseline_schema_version"} {
		if v, present := res[key]; !present || v != nil {
			t.Errorf("%s = %v (present %v), want null", key, v, present)
		}
	}
}
