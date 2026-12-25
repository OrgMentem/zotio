// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// importGenericEnvelope is the parent `import <resource>` command's stable
// {"succeeded","failed","skipped"} output contract.
type importGenericEnvelope struct {
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

func writeImportGenericFixture(t *testing.T, content string) string {
	t.Helper()
	filePath := filepath.Join(t.TempDir(), "records.jsonl")
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write import fixture: %v", err)
	}
	return filePath
}

// runImportGeneric executes `import <resource>` with the given flags/args and
// decodes stdout as the command's own envelope (not the shared mutation one:
// this command keeps its pre-existing succeeded/failed/skipped contract).
func runImportGeneric(t *testing.T, flags *rootFlags, args ...string) (importGenericEnvelope, string, string, error) {
	t.Helper()
	cmd := newImportCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()

	var env importGenericEnvelope
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
			t.Fatalf("decode envelope %q: %v", out.String(), decodeErr)
		}
	}
	return env, out.String(), errOut.String(), err
}

// recordingImportServer counts write requests and reports every object of
// each request created.
func recordingImportServer(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var objects []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&objects); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		success := map[string]string{}
		for i := range objects {
			success[strconv.Itoa(i)] = "ABCD2345"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": success, "unchanged": map[string]any{}, "failed": map[string]any{}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return srv, &requests
}

// The write gate is the point of this command: without --yes nothing is
// posted, including under --agent, which only changes formatting.
func TestGenericImportPreviewsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{asJSON: true, maxChanges: -1}},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, maxChanges: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, requests := recordingImportServer(t)

			filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n{\"title\":\"B\"}\n")
			flags := tc.flags
			env, raw, _, err := runImportGeneric(t, &flags, "items", "--input", filePath)
			if err != nil {
				t.Fatalf("preview returned error: %v (%s)", err, raw)
			}
			if *requests != 0 {
				t.Fatalf("preview issued %d HTTP request(s); want none", *requests)
			}
			// Nothing was applied yet, so the preview reports zero successes
			// even though two records were parsed and would be posted.
			if env.Succeeded != 0 || env.Failed != 0 || env.Skipped != 0 {
				t.Fatalf("envelope = %+v, want a zero-write preview (%s)", env, raw)
			}
		})
	}
}

// --yes posts the records together: two records cost one request.
func TestGenericImportAppliesUnderYes(t *testing.T) {
	_, requests := recordingImportServer(t)

	filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n{\"title\":\"B\"}\n")
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	env, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil {
		t.Fatalf("apply returned error: %v (%s)", err, raw)
	}
	if *requests != 1 {
		t.Fatalf("posted %d request(s), want 1 for 2 records", *requests)
	}
	if env.Succeeded != 2 || env.Failed != 0 {
		t.Fatalf("envelope = %+v, want 2 succeeded, 0 failed (%s)", env, raw)
	}
}

// --dry-run always wins over --yes: it must behave exactly like a bare preview.
func TestGenericImportDryRunBeatsYes(t *testing.T) {
	_, requests := recordingImportServer(t)

	filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n")
	flags := &rootFlags{asJSON: true, yes: true, dryRun: true, maxChanges: -1}
	env, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil {
		t.Fatalf("dry-run returned error: %v (%s)", err, raw)
	}
	if *requests != 0 {
		t.Fatalf("--dry-run --yes issued %d HTTP request(s); want none", *requests)
	}
	if env.Succeeded != 0 {
		t.Fatalf("envelope = %+v, want zero successes under --dry-run", env)
	}
}

// Each parsed record charges one op against --max-changes; the whole run must
// be refused before any record reaches the network.
func TestGenericImportChargesEachRecordAgainstMaxChanges(t *testing.T) {
	_, requests := recordingImportServer(t)

	filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n{\"title\":\"B\"}\n{\"title\":\"C\"}\n")
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: 2}
	_, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err == nil {
		t.Fatalf("expected a max-changes refusal, got none (%s)", raw)
	}
	if *requests != 0 {
		t.Fatalf("posted %d request(s) before the gate refused the run; want none", *requests)
	}
}

// Blank and #-comment lines are counted as skipped and never become an op, so
// they are never posted.
func TestGenericImportSkipsBlankAndCommentLines(t *testing.T) {
	_, requests := recordingImportServer(t)

	content := "\n# a comment\n{\"title\":\"A\"}\n   \n# another comment\n"
	filePath := writeImportGenericFixture(t, content)
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	env, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil {
		t.Fatalf("apply returned error: %v (%s)", err, raw)
	}
	if *requests != 1 {
		t.Fatalf("posted %d request(s), want exactly 1 (blank/comment lines must never post)", *requests)
	}
	if env.Succeeded != 1 {
		t.Fatalf("succeeded = %d, want 1 (%s)", env.Succeeded, raw)
	}
	if env.Skipped != 4 {
		t.Fatalf("skipped = %d, want 4 (two blank lines, two comment lines) (%s)", env.Skipped, raw)
	}
	if env.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (%s)", env.Failed, raw)
	}
}

// --input - must read from the command's own reader, never the process's real
// stdin: a stdio MCP server pipes the JSON-RPC transport over os.Stdin, so
// reading it directly would corrupt the session.
func TestGenericImportReadsStdinFromCommandReader(t *testing.T) {
	_, requests := recordingImportServer(t)

	// Point the real process stdin at an already-closed pipe. If the command
	// fell back to os.Stdin it would read zero records (immediate EOF)
	// instead of the one record supplied through cmd.SetIn below.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	origStdin := os.Stdin
	os.Stdin = pr
	t.Cleanup(func() {
		os.Stdin = origStdin
		pr.Close()
	})

	cmd := newImportCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(strings.NewReader("{\"title\":\"From cmd.SetIn\"}\n"))
	cmd.SetArgs([]string{"items", "--input", "-"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import from stdin: %v (%s)", err, out.String())
	}

	if *requests != 1 {
		t.Fatalf("posted %d request(s), want 1: command must read cmd.InOrStdin(), not the process stdin", *requests)
	}
	var env importGenericEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope %q: %v", out.String(), err)
	}
	if env.Succeeded != 1 {
		t.Fatalf("succeeded = %d, want 1 (%s)", env.Succeeded, out.String())
	}
}

// The preview renders the real plan (mode, planned operations, endpoint).
func TestGenericImportPreviewShowsPlan(t *testing.T) {
	_, requests := recordingImportServer(t)
	filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n{\"title\":\"B\"}\n")
	flags := &rootFlags{asJSON: true, maxChanges: -1}
	_, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if *requests != 0 {
		t.Fatalf("preview posted %d requests", *requests)
	}
	var env struct {
		Mode string `json:"mode"`
		Plan struct {
			Operations []struct {
				Changes []struct {
					Field string `json:"field"`
					Add   any    `json:"add"`
				} `json:"changes"`
			} `json:"operations"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	if env.Mode != "preview" || len(env.Plan.Operations) != 2 {
		t.Fatalf("want preview with 2 planned ops, got %s", raw)
	}
	if !strings.Contains(raw, "POST /items") {
		t.Fatalf("plan lacks endpoint: %s", raw)
	}
}

// A JSONL line that is not a JSON object (null decodes to a nil map without an
// error) is a parse failure, never a create op.
func TestGenericImportRejectsNonObjectLines(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantPosts   int
		wantFailed  int
	}{
		{"null line", "null\n{\"title\":\"A\"}\n", 1, 1},
		{"only null", "null\n", 0, 1},
		{"array line", "[1]\n{\"title\":\"A\"}\n", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, requests := recordingImportServer(t)
			filePath := writeImportGenericFixture(t, tc.input)
			flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
			env, raw, errOut, _ := runImportGeneric(t, flags, "items", "--input", filePath)
			if *requests != tc.wantPosts {
				t.Fatalf("posted %d request(s), want %d (%s)", *requests, tc.wantPosts, raw)
			}
			if env.Failed != tc.wantFailed {
				t.Fatalf("failed = %d, want %d (%s)", env.Failed, tc.wantFailed, raw)
			}
			if !strings.Contains(errOut, "skipping invalid JSON") {
				t.Fatalf("stderr = %q, want a skip warning", errOut)
			}
		})
	}
}

// A 2xx is applied only when its body is a batch envelope attributing the one
// record; any other body leaves the dispatched write unproven.
func TestGenericImportRequiresAttributableEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body  string
		wantApplied bool
		wantReason  string
	}{
		{name: "success", body: `{"successful":{"0":{"key":"ABCD2345"}},"success":{"0":"ABCD2345"},"unchanged":{},"failed":{}}`, wantApplied: true},
		{name: "failed", body: `{"failed":{"0":{"code":400,"message":"bad itemType"}}}`, wantReason: "bad itemType"},
		{name: "empty", body: ``, wantReason: "not valid JSON"},
		{name: "html", body: `<html>proxy</html>`, wantReason: "not valid JSON"},
		{name: "truncated", body: `{"successful":{"0":`, wantReason: "not valid JSON"},
		{name: "singleton", body: `{"key":"ABCD2345"}`, wantReason: "not a batch envelope"},
		{name: "empty envelope", body: `{"successful":{},"failed":{}}`, wantReason: "attributed 0 of 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n")
			flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
			env, raw, stderr, err := runImportGeneric(t, flags, "items", "--input", filePath)
			if tc.wantApplied {
				if err != nil || env.Succeeded != 1 {
					t.Fatalf("want applied, got err=%v env=%+v (%s)", err, env, raw)
				}
				return
			}
			if err == nil || env.Succeeded != 0 || env.Failed != 1 {
				t.Fatalf("want failure, got err=%v env=%+v (%s)", err, env, raw)
			}
			if !strings.Contains(stderr, tc.wantReason) {
				t.Fatalf("stderr %q lacks %q", stderr, tc.wantReason)
			}
			if tc.name != "failed" && !strings.Contains(raw, `"conflict"`) {
				t.Fatalf("invalid 2xx must be journaled as a conflict: %s", raw)
			}
		})
	}
}

// `import <resource>` writes through the Web API only, so a connector route is
// refused before any request, in a preview as under --yes.
func TestGenericImportRefusesConnectorRoute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "via preview", flags: rootFlags{via: "connector"}},
		{name: "via apply", flags: rootFlags{via: "connector", yes: true}},
		{name: "target preview", flags: rootFlags{connectorTarget: "C78"}},
		{name: "target apply", flags: rootFlags{connectorTarget: "C78", via: "web", yes: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, requests := recordingImportServer(t)
			filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\n")
			flags := tc.flags
			flags.asJSON, flags.maxChanges = true, -1
			_, raw, _, err := runImportGeneric(t, &flags, "items", "--input", filePath)
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--via web") {
				t.Fatalf("err = %v (exit %d), want a usage error naming --via web (%s)", err, ExitCode(err), raw)
			}
			if *requests != 0 {
				t.Fatalf("sent %d request(s), want none", *requests)
			}
		})
	}
}

// A keyed update Zotero answers as unchanged wrote nothing: it is a no-op, not
// an applied (and journaled) write.
func TestGenericImportUnchangedUpdateIsNoOp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":{},"unchanged":{"0":"ABCD2345"},"failed":{}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	filePath := writeImportGenericFixture(t, "{\"key\":\"ABCD2345\",\"version\":7,\"itemType\":\"book\",\"title\":\"A\"}\n")
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	env, raw, _, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil || env.Succeeded != 0 || env.Failed != 0 {
		t.Fatalf("err=%v env=%+v, want a clean run with nothing applied (%s)", err, env, raw)
	}
	var out struct {
		Result struct {
			Summary struct {
				NoOp int `json:"no_op"`
			} `json:"summary"`
		} `json:"result"`
		Journal map[string]any `json:"journal"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	if out.Result.Summary.NoOp != 1 || out.Journal["run_id"] != nil {
		t.Fatalf("want one no_op and no journaled run: %s", raw)
	}
}

// A preview that exits non-zero for a bad line says so in its envelope too.
func TestGenericImportPreviewCountsInvalidLines(t *testing.T) {
	filePath := writeImportGenericFixture(t, "{\"title\":\"A\"}\nnot json\n")
	_, raw, _, err := runImportGeneric(t, &rootFlags{asJSON: true, maxChanges: -1}, "items", "--input", filePath)
	if err == nil {
		t.Fatalf("preview of a bad line exited 0: %s", raw)
	}
	var out struct {
		OK   bool `json:"ok"`
		Plan struct {
			Summary struct {
				Invalid int `json:"invalid"`
			} `json:"summary"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	if out.OK || out.Plan.Summary.Invalid != 1 {
		t.Fatalf("ok=%v invalid=%d, want false and 1: %s", out.OK, out.Plan.Summary.Invalid, raw)
	}
}

// A UTF-8 byte order mark before the first line is not part of the record.
func TestGenericImportAcceptsByteOrderMark(t *testing.T) {
	_, requests := recordingImportServer(t)
	filePath := writeImportGenericFixture(t, "\ufeff{\"title\":\"A\"}\n")
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	env, raw, stderr, err := runImportGeneric(t, flags, "items", "--input", filePath)
	if err != nil || env.Succeeded != 1 || env.Failed != 0 || *requests != 1 {
		t.Fatalf("err=%v env=%+v requests=%d stderr=%q (%s)", err, env, *requests, stderr, raw)
	}
}

// A Latin-1 file would arrive with its letters replaced; a long note is a
// record like any other.
func TestImportGenericChecksTheEncodingAndTakesLongLines(t *testing.T) {
	srv, requests := recordingImportServer(t)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	path := writeImportGenericFixture(t, "{\"itemType\":\"book\",\"title\":\"Fine\"}\n{\"itemType\":\"book\",\"title\":\"\xdcber\"}\n")
	if _, _, _, err := runImportGeneric(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "items", "--input", path); ExitCode(err) != 2 || !strings.Contains(err.Error(), "line 2") || *requests != 0 {
		t.Fatalf("err = %v after %d requests, want a refusal that names line 2", err, *requests)
	}
	path = writeImportGenericFixture(t, `{"itemType":"note","note":"`+strings.Repeat("a", 2<<20)+`"}`+"\n")
	if env, _, _, err := runImportGeneric(t, &rootFlags{asJSON: true, maxChanges: -1}, "items", "--input", path); err != nil || env.Failed != 0 {
		t.Fatalf("long line: %+v, err = %v", env, err)
	}
}
