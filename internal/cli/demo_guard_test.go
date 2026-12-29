// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"zotio/internal/connector"
)

// fakeZoteroTransport stands in for a running Zotero desktop: it answers every
// request with an item of the "real" library and records it.
type fakeZoteroTransport struct {
	mu   sync.Mutex
	seen []string
}

func (f *fakeZoteroTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.seen = append(f.seen, req.Method+" "+req.URL.String())
	f.mu.Unlock()
	body := `[{"key":"REAL2345","version":7,"data":{"key":"REAL2345","version":7,"itemType":"book","title":"Private real title"}}]`
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}, "Last-Modified-Version": {"7"}, "Total-Results": {"1"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (f *fakeZoteroTransport) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// withFakeZotero makes a fake desktop answer all HTTP of this test. The client
// falls back to http.DefaultTransport when it is not the standard type.
func withFakeZotero(t *testing.T) *fakeZoteroTransport {
	t.Helper()
	fake := &fakeZoteroTransport{}
	oldTransport, oldPing := http.DefaultTransport, connectorPing
	http.DefaultTransport = fake
	connectorPing = func(context.Context, *connector.Client) error { return nil }
	t.Cleanup(func() { http.DefaultTransport, connectorPing = oldTransport, oldPing })
	return fake
}

func runDemoGuardRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	defer SnapshotGlobals()()
	cmd := RootCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := ExecuteRootInProcess(t.Context(), cmd)
	return out.String(), err
}

func TestDemoModeReadsStayInTheSampleLibrary(t *testing.T) {
	isolateDemoEnv(t, "1")
	runDemoCmd(t)
	fake := withFakeZotero(t)

	for _, args := range [][]string{
		{"items", "list"},
		{"items", "list", "--data-source", "auto"},
		{"items", "list", "--data-source", "local"},
		{"items", "top"},
		{"items", "recent"},
		{"items", "get", "ATTE222A"},
		{"collections", "list"},
		{"tags", "audit"},
		{"search", "attention"},
		{"reading-list"},
		{"annotations", "timeline"},
		{"annotations", "export"},
		{"export", "items", "--limit", "5"},
		{"library", "stats"},
	} {
		out, err := runDemoGuardRoot(t, append(args, "--json")...)
		if err != nil {
			t.Errorf("%v: %v", args, err)
		}
		if out == "" || strings.Contains(out, "REAL2345") {
			t.Errorf("%v did not answer from the sample library: %.200s", args, out)
		}
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Errorf("demo reads sent requests: %v", seen)
	}
}

func TestDemoRejectsAnExplicitDifferentMirror(t *testing.T) {
	isolateDemoEnv(t, "1")
	report := runDemoCmd(t)
	other := filepath.Join(t.TempDir(), "data.db")
	if _, err := seedDemoStore(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"analytics", "--type", "items"}, {"workflow", "status"}, {"search", "attention"}} {
		if _, err := runDemoGuardRoot(t, append(args, "--db", other)...); ExitCode(err) != 9 || !strings.Contains(err.Error(), "ZOTIO_DEMO") {
			t.Errorf("%v with another mirror = %v, want a demo refusal", args, err)
		}
	}
	if _, err := runDemoGuardRoot(t, "analytics", "--type", "items", "--db", report.DBPath); err != nil {
		t.Fatalf("explicit sample mirror: %v", err)
	}
}

// The mirror of the test above: without demo mode the same read is live, so
// the fake desktop would have caught a leak.
func TestAutoReadOutsideDemoModeIsStillLive(t *testing.T) {
	isolateDemoEnv(t, "0")
	fake := withFakeZotero(t)
	out, err := runDemoGuardRoot(t, "items", "list", "--json")
	if err != nil || !strings.Contains(out, "REAL2345") || len(fake.requests()) == 0 {
		t.Fatalf("items list = %.200s, %v; requests %v", out, err, fake.requests())
	}
}

func TestDemoModeRefusesWhatNeedsTheRealLibrary(t *testing.T) {
	isolateDemoEnv(t, "1")
	report := runDemoCmd(t)
	fake := withFakeZotero(t)
	before, err := os.ReadFile(report.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "out.bib")

	for _, args := range [][]string{
		{"items", "list", "--data-source", "live"},
		{"annotations", "timeline", "--refresh"},
		{"items", "fulltext", "ATTE222A", "--refresh"},
		{"sync"},
		{"watch"},
		{"tail"},
		{"workflow", "archive"},
		{"groups", "list"},
		{"items", "cite", "ATTE222A"},
		{"items", "bibliography", "--scope", "item:ATTE222A"},
		{"items", "file", "ATTE222A"},
		{"collections", "export", "ABCD2345", "--format", "bibtex"},
		{"export", "snapshot", "--format", "bibtex", "--output", snapshot},
		{"doctor", "--ensure-live"},
		// Applied writes, then a preview that has to read the item first.
		{"items", "update", "ATTE222A", "--title", "x", "--yes"},
		{"items", "delete", "ATTE222A", "--yes"},
		{"tags", "rename", "--from", "a", "--to", "b", "--yes"},
		{"collections", "create", "--name", "x", "--yes"},
		{"items", "update", "ATTE222A", "--title", "x"},
	} {
		_, err := runDemoGuardRoot(t, args...)
		if ExitCode(err) != 9 || !strings.Contains(err.Error(), "ZOTIO_DEMO") {
			t.Errorf("%v = %v (exit %d), want exit 9 naming ZOTIO_DEMO", args, err, ExitCode(err))
		}
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Errorf("refused commands sent requests: %v", seen)
	}
	after, err := os.ReadFile(report.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused command changed demo.db")
	}
}

// A stored "live" is as explicit as a typed one, but it must not stop the
// commands that never read a library.
func TestDemoModeWithALiveProfile(t *testing.T) {
	isolateDemoEnv(t, "1")
	t.Setenv("ZOTIO_DEMO", "0")
	if _, err := runDemoGuardRoot(t, "profile", "save", "lab", "--data-source", "live"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOTIO_DEMO", "1")
	for _, args := range [][]string{{"demo"}, {"version"}, {"doctor"}} {
		if _, err := runDemoGuardRoot(t, append(args, "--profile", "lab")...); err != nil {
			t.Errorf("%v with a live profile: %v", args, err)
		}
	}
	if _, err := runDemoGuardRoot(t, "items", "list", "--profile", "lab"); ExitCode(err) != 9 {
		t.Errorf("items list with a live profile = %v, want exit 9", err)
	}
}

// doctor reports demo mode instead of probing the desktop or failing on it.
func TestDoctorInDemoModeContactsNothing(t *testing.T) {
	isolateDemoEnv(t, "1")
	runDemoCmd(t)
	fake := withFakeZotero(t)
	out, err := runDemoGuardRoot(t, "doctor", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if api, _ := report["api"].(string); !strings.Contains(api, "ZOTIO_DEMO") || doctorCheckFailed(api) {
		t.Errorf("api = %q, want a passing note naming ZOTIO_DEMO", api)
	}
	if seen := fake.requests(); len(seen) != 0 {
		t.Errorf("doctor sent requests: %v", seen)
	}
}
