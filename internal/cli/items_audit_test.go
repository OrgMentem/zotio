// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/store"
)

func auditIsolateEnv(t *testing.T, baseURL string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTIO_DEMO", "0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if baseURL != "" {
		t.Setenv("ZOTERO_BASE_URL", baseURL)
	} else {
		t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	}
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	savedNoColor := noColor
	savedHuman := humanFriendly
	t.Cleanup(func() {
		setActiveGroupID(savedGroup)
		noColor = savedNoColor
		humanFriendly = savedHuman
	})
}

func auditSeedDB(t *testing.T, items []json.RawMessage) {
	t.Helper()
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		_ = db.Close()
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func runItemsAudit(t *testing.T, flags *rootFlags, args ...string) (string, string, error) {
	t.Helper()
	cmd := newItemsAuditCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errBuf.String(), err
}

type auditRoundTripFunc func(*http.Request) (*http.Response, error)

func (f auditRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func redirectAuditLocalAPI(t *testing.T, srv *httptest.Server, c *client.Client) {
	t.Helper()
	targetHost := strings.TrimPrefix(srv.URL, "http://")
	base := srv.Client().Transport
	c.HTTPClient.Transport = auditRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = targetHost
		return base.RoundTrip(clone)
	})
}

func auditOpenDB(t *testing.T) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return localQueryStore{db}
}

func runItemsAuditVerifyFiles(t *testing.T, flags *rootFlags, c *client.Client, limit int, sel scopeSelection) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	flags.output = &out
	flags.errorOutput = &errOut
	err := runVerifyAttachmentFilesWithClient(cmd, auditOpenDB(t), flags, c, limit, sel)
	return out.String(), err
}

func assertVerifyFilesPrecondition(t *testing.T, out string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("verify-files succeeded, want live_local_api refusal")
	}
	if code := ExitCode(err); code != 9 {
		t.Fatalf("exit code = %d, want 9: %v", code, err)
	}
	var env preconditionUnmetEnvelope
	if decodeErr := json.Unmarshal([]byte(out), &env); decodeErr != nil {
		t.Fatalf("decode precondition envelope %q: %v", out, decodeErr)
	}
	if env.Kind != "precondition_unmet" || env.Precondition != preconditionLiveLocalAPI {
		t.Fatalf("envelope = %+v, want precondition_unmet/live_local_api", env)
	}
	if env.Capability != "items audit" {
		t.Fatalf("capability = %q, want items audit", env.Capability)
	}
	if strings.Contains(out, `"broken"`) || strings.Contains(out, `"checked"`) {
		t.Fatalf("refusal included a file-verification report: %s", out)
	}
}

func TestItemsAuditVerifyFilesRefusesUnavailablePlane(t *testing.T) {
	fastRetryBackoff(t)
	attachment := json.RawMessage(`{"key":"PDF1","version":1,"data":{"key":"PDF1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"paper.pdf"}}`)

	t.Run("unreachable_local_API", func(t *testing.T) {
		fastRetryBackoff(t)
		const secret = "SECRET-PROBE-KEY"
		auditIsolateEnv(t, "http://localhost:23119/api/users/0?api_key="+secret)
		auditSeedDB(t, []json.RawMessage{attachment})
		flags := &rootFlags{asJSON: true, timeout: time.Second}
		c, clientErr := flags.newClient()
		if clientErr != nil {
			t.Fatalf("new client: %v", clientErr)
		}
		c.HTTPClient.Transport = auditRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("connection refused")
		})

		out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
		assertVerifyFilesPrecondition(t, out, err)
		if strings.Contains(out, secret) || strings.Contains(err.Error(), secret) {
			t.Fatalf("probe refusal leaked the API key: output=%q error=%q", out, err)
		}
		if !strings.Contains(out, "GET /items?limit=1 failed: connection refused") {
			t.Fatalf("probe detail = %q, want method, relative path, and transport cause", out)
		}
	})

	t.Run("Web_API_base", func(t *testing.T) {
		auditIsolateEnv(t, "https://api.zotero.org/users/123")
		auditSeedDB(t, []json.RawMessage{attachment})
		flags := &rootFlags{asJSON: true, timeout: time.Second}
		c, clientErr := flags.newClient()
		if clientErr != nil {
			t.Fatalf("new client: %v", clientErr)
		}

		out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
		assertVerifyFilesPrecondition(t, out, err)
	})
}

func TestItemsAuditVerifyFilesProbeBypassesCache(t *testing.T) {
	auditIsolateEnv(t, "http://localhost:23119/api/users/0")
	auditSeedDB(t, nil)
	flags := &rootFlags{asJSON: true, timeout: time.Second}
	c, err := flags.newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	var requests int
	c.HTTPClient.Transport = auditRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		status := http.StatusOK
		body := "[]"
		if requests > 1 {
			status = http.StatusNotFound
			body = "desktop stopped"
		}
		return &http.Response{
			StatusCode: status,
			Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	probePath := brokenAttachmentProbe()
	if _, warmErr := c.Get(probePath, nil); warmErr != nil {
		t.Fatalf("warm probe cache: %v", warmErr)
	}

	out, runErr := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
	assertVerifyFilesPrecondition(t, out, runErr)
	if requests != 2 {
		t.Fatalf("transport requests = %d, want an uncached probe after the cached GET", requests)
	}
}

func TestItemsAuditVerifyFilesPropagatesAttachmentRequestError(t *testing.T) {
	restoreBackoff := client.SetRetryBackoffBaseForTest(time.Millisecond)
	t.Cleanup(restoreBackoff)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/items"):
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/items/PDF1/file/view/url"):
			http.Error(w, "temporary failure", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	auditIsolateEnv(t, "http://localhost:23119/api/users/0")
	auditSeedDB(t, []json.RawMessage{
		json.RawMessage(`{"key":"PDF1","version":1,"data":{"key":"PDF1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"paper.pdf"}}`),
	})
	flags := &rootFlags{asJSON: true, timeout: time.Second}
	c, clientErr := flags.newClient()
	if clientErr != nil {
		t.Fatalf("new client: %v", clientErr)
	}
	redirectAuditLocalAPI(t, srv, c)

	out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
	if err == nil {
		t.Fatalf("verify-files output a false broken-file report: %s", out)
	}
	if code := ExitCode(err); code != 5 {
		t.Fatalf("exit code = %d, want API failure exit 5: %v", code, err)
	}
	if !strings.Contains(err.Error(), "resolving attachment PDF1 file status") {
		t.Fatalf("error = %v, want attachment request context", err)
	}
	var buf bytes.Buffer
	PrintErrorJSON(&buf, err)
	var envelope struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	}
	if decodeErr := json.Unmarshal(buf.Bytes(), &envelope); decodeErr != nil {
		t.Fatalf("decode API error object %q: %v", buf.String(), decodeErr)
	}
	if envelope.Code != 5 || !strings.Contains(envelope.Message, "resolving attachment PDF1 file status") {
		t.Fatalf("API error object = %+v, want code=5 and attachment request context", envelope)
	}
	if strings.Contains(out, `"broken"`) {
		t.Fatalf("request failure became a broken-file report: %s", out)
	}
}

func decodeAuditMap(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("decode audit JSON %q: %v", s, err)
	}
	return m
}

func decodeAuditSlice(t *testing.T, raw json.RawMessage) []map[string]any {
	t.Helper()
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("decode audit slice %q: %v", string(raw), err)
	}
	return arr
}

func decodeAuditFindings(t *testing.T, raw json.RawMessage) []Finding {
	t.Helper()
	var findings []Finding
	if err := json.Unmarshal(raw, &findings); err != nil {
		t.Fatalf("decode findings %q: %v", string(raw), err)
	}
	return findings
}

func TestAuditMissingTagsNeedsDOIForSubjectEnrichment(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, []json.RawMessage{json.RawMessage(`{"key":"BOOK","data":{"itemType":"book"}}`)})
	out, _, err := runItemsAudit(t, &rootFlags{asJSON: true}, "--missing-tags")
	if err != nil {
		t.Fatal(err)
	}
	findings := decodeAuditFindings(t, decodeAuditMap(t, out)["findings"])
	if len(findings) != 1 || findings[0].ItemKey != "BOOK" || findings[0].Autofixable || findings[0].RecommendedAction != nil {
		t.Fatalf("book without a DOI should not offer subject enrichment: %+v", findings)
	}
}

func TestAuditEmptyScopeDoesNotSelectTheLibrary(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, []json.RawMessage{json.RawMessage(`{"key":"BOOK","data":{"itemType":"book"}}`)})
	out, _, err := runItemsAudit(t, &rootFlags{asJSON: true}, "--scope", " ", "--missing-tags")
	if ExitCode(err) != 2 || out != "" {
		t.Fatalf("empty scope: output %q, err %v; want usage error and no findings", out, err)
	}
}

// TestItemsAuditCmd executes the real Cobra command against a seeded local store.
// It covers flag routing, default summary, JSON finding fields, severity, verify-files
// and human output without ever reaching localhost:23119.
func TestItemsAuditCmd(t *testing.T) {
	// Area 2 helper: verify selectedItemsAuditChecks default set.
	t.Run("no_flag_default_set", func(t *testing.T) {
		checks := selectedItemsAuditChecks(false, false, false, false, false, scopeSelection{})
		if len(checks) != 0 {
			t.Fatalf("selectedItemsAuditChecks() = %v, want empty (summary mode)", checks)
		}
		all := selectedItemsAuditChecks(true, true, true, true, true, scopeSelection{})
		if len(all) != 5 {
			t.Fatalf("all checks = %d, want 5", len(all))
		}
		wantNames := map[string]bool{
			"missing_pdf":      true,
			"missing_abstract": true,
			"missing_doi":      true,
			"missing_tags":     true,
			"missing_citation": true,
		}
		for _, c := range all {
			if !wantNames[c.name] {
				t.Fatalf("unexpected check %q", c.name)
			}
			delete(wantNames, c.name)
		}
		if len(wantNames) != 0 {
			t.Fatalf("missing checks %v", wantNames)
		}

		// No flag at all should return the audit summary (human and JSON).
		auditIsolateEnv(t, "")
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1"}}`),
			json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"P2","DOI":"10/x","abstractNote":"abs","tags":[{"tag":"t"}],"creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J"}}`),
			json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		})
		// JSON summary path
		flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		out, _, err := runItemsAudit(t, flags)
		if err != nil {
			t.Fatalf("audit default JSON: %v", err)
		}
		var summary itemsAuditSummary
		if err := json.Unmarshal([]byte(out), &summary); err != nil {
			t.Fatalf("decode summary %q: %v", out, err)
		}
		if summary.TopLevelItems != 2 {
			t.Fatalf("top_level_items = %d, want 2", summary.TopLevelItems)
		}
		if summary.Findings == nil {
			t.Fatalf("findings is nil, want empty slice")
		}
		// Human summary path (non-JSON) should print counts via printItemsAuditSummary.
		// Piped (non-TTY) output without --json is the same JSON summary.
		flags2 := &rootFlags{timeout: 2 * time.Second}
		pipedOut, _, err := runItemsAudit(t, flags2)
		if err != nil {
			t.Fatalf("audit default piped: %v", err)
		}
		var pipedSummary itemsAuditSummary
		if err := json.Unmarshal([]byte(pipedOut), &pipedSummary); err != nil {
			t.Fatalf("decode piped summary %q: %v", pipedOut, err)
		}
		if pipedSummary.TopLevelItems != 2 || pipedSummary.Findings == nil {
			t.Fatalf("piped summary = %+v, want the same object as --json", pipedSummary)
		}
		// Human text comes from printItemsAuditSummary (terminal only).
		var humanBuf bytes.Buffer
		humanCmd := &cobra.Command{}
		humanCmd.SetOut(&humanBuf)
		if err := printItemsAuditSummary(humanCmd, summary); err != nil {
			t.Fatalf("printItemsAuditSummary: %v", err)
		}
		humanOut := humanBuf.String()
		if !strings.Contains(humanOut, "Scope:") || !strings.Contains(humanOut, "top-level items") {
			t.Fatalf("human summary %q missing Scope line", humanOut)
		}
		for _, check := range []string{"missing-pdf", "missing-abstract", "missing-doi", "missing-tags", "missing-citation"} {
			if !strings.Contains(humanOut, check) {
				t.Fatalf("human summary %q missing check %q", humanOut, check)
			}
		}
	})

	t.Run("check_flags_isolated", func(t *testing.T) {
		type tc struct {
			name      string
			flag      string
			checkName string
			dirty     json.RawMessage
			attach    json.RawMessage
		}
		cases := []tc{
			{
				name:      "missing-pdf",
				flag:      "--missing-pdf",
				checkName: "missing_pdf",
				dirty:     json.RawMessage(`{"key":"MPDF","version":1,"data":{"key":"MPDF","itemType":"journalArticle","title":"Needs PDF","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/mpdf","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
				attach:    nil,
			},
			{
				name:      "missing-abstract",
				flag:      "--missing-abstract",
				checkName: "missing_abstract",
				dirty:     json.RawMessage(`{"key":"MABS","version":1,"data":{"key":"MABS","itemType":"journalArticle","title":"Needs Abstract","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/mabs","tags":[{"tag":"t"}]}}`),
				attach:    json.RawMessage(`{"key":"A_MABS","version":1,"data":{"key":"A_MABS","itemType":"attachment","parentItem":"MABS","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
			},
			{
				name:      "missing-doi",
				flag:      "--missing-doi",
				checkName: "missing_doi",
				dirty:     json.RawMessage(`{"key":"MDOI","version":1,"data":{"key":"MDOI","itemType":"journalArticle","title":"Needs DOI","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
				attach:    json.RawMessage(`{"key":"A_MDOI","version":1,"data":{"key":"A_MDOI","itemType":"attachment","parentItem":"MDOI","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
			},
			{
				name:      "missing-tags",
				flag:      "--missing-tags",
				checkName: "missing_tags",
				dirty:     json.RawMessage(`{"key":"MTAG","version":1,"data":{"key":"MTAG","itemType":"journalArticle","title":"Needs Tags","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/mtag","abstractNote":"abs"}}`),
				attach:    json.RawMessage(`{"key":"A_MTAG","version":1,"data":{"key":"A_MTAG","itemType":"attachment","parentItem":"MTAG","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
			},
			{
				name:      "missing-citation",
				flag:      "--missing-citation",
				checkName: "missing_citation",
				dirty:     json.RawMessage(`{"key":"MCIT","version":1,"data":{"key":"MCIT","itemType":"journalArticle","title":"Needs Citation","date":"2020","publicationTitle":"J","DOI":"10/mcit","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
				attach:    json.RawMessage(`{"key":"A_MCIT","version":1,"data":{"key":"A_MCIT","itemType":"attachment","parentItem":"MCIT","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				auditIsolateEnv(t, "")
				clean := json.RawMessage(`{"key":"CLEAN","version":1,"data":{"key":"CLEAN","itemType":"journalArticle","title":"Clean","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/clean","abstractNote":"abs","tags":[{"tag":"t"}]}}`)
				cleanAttach := json.RawMessage(`{"key":"A_CLEAN","version":1,"data":{"key":"A_CLEAN","itemType":"attachment","parentItem":"CLEAN","contentType":"application/pdf","linkMode":"imported_file","filename":"clean.pdf"}}`)
				items := []json.RawMessage{clean, cleanAttach, tc.dirty}
				if tc.attach != nil {
					items = append(items, tc.attach)
				}
				auditSeedDB(t, items)

				flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
				out, _, err := runItemsAudit(t, flags, tc.flag)
				if err != nil {
					t.Fatalf("audit %s: %v", tc.flag, err)
				}
				m := decodeAuditMap(t, out)
				raw, ok := m[tc.checkName]
				if !ok {
					t.Fatalf("check %q missing in output %v", tc.checkName, m)
				}
				rows := decodeAuditSlice(t, raw)
				if len(rows) != 1 {
					t.Fatalf("%s rows = %d, want 1: %v", tc.checkName, len(rows), rows)
				}
				wantKey := map[string]string{"missing_pdf": "MPDF", "missing_abstract": "MABS", "missing_doi": "MDOI", "missing_tags": "MTAG", "missing_citation": "MCIT"}[tc.checkName]
				if got := sqlStringValue(rows[0]["key"]); got != wantKey {
					t.Fatalf("%s key = %q, want %q", tc.checkName, got, wantKey)
				}
				fRaw, ok := m["findings"]
				if !ok {
					t.Fatalf("findings missing for %s", tc.checkName)
				}
				findings := decodeAuditFindings(t, fRaw)
				if len(findings) != 1 {
					t.Fatalf("findings = %d, want 1 for %s: %+v", len(findings), tc.checkName, findings)
				}
				if findings[0].Kind != tc.checkName {
					t.Fatalf("finding kind = %q, want %q", findings[0].Kind, tc.checkName)
				}
				if f := findings[0]; f.Kind == "missing_tags" && (!f.Autofixable || f.RecommendedAction == nil || f.RecommendedAction.Command != "zotio items enrich --missing-subjects --keys-from -") {
					t.Errorf("untagged article has no subject enrichment action: %+v", f)
				}

				otherFlags := map[string]string{
					"missing_pdf":      "--missing-pdf",
					"missing_abstract": "--missing-abstract",
					"missing_doi":      "--missing-doi",
					"missing_tags":     "--missing-tags",
					"missing_citation": "--missing-citation",
				}
				for otherName, otherFlag := range otherFlags {
					if otherName == tc.checkName {
						continue
					}
					flags2 := &rootFlags{asJSON: true, timeout: 2 * time.Second}
					out2, _, err := runItemsAudit(t, flags2, otherFlag)
					if err != nil {
						t.Fatalf("audit other %s: %v", otherFlag, err)
					}
					m2 := decodeAuditMap(t, out2)
					raw2 := m2[otherName]
					rows2 := decodeAuditSlice(t, raw2)
					if len(rows2) != 0 {
						t.Fatalf("other check %s on %s store returned %d rows, want 0: %v", otherName, tc.name, len(rows2), rows2)
					}
					f2 := decodeAuditFindings(t, m2["findings"])
					if len(f2) != 0 {
						t.Fatalf("other check %s findings = %d, want 0: %+v", otherName, len(f2), f2)
					}
				}
			})
		}
	})

	t.Run("json_finding_fields", func(t *testing.T) {
		auditIsolateEnv(t, "")
		// Seed an item missing DOI (high severity, autofixable, command action) plus a clean control.
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"MCLEAN","version":1,"data":{"key":"MCLEAN","itemType":"journalArticle","title":"Clean","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/clean","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_MCLEAN","version":1,"data":{"key":"A_MCLEAN","itemType":"attachment","parentItem":"MCLEAN","contentType":"application/pdf","linkMode":"imported_file","filename":"clean.pdf"}}`),
			json.RawMessage(`{"key":"JDOI","version":1,"data":{"key":"JDOI","itemType":"journalArticle","title":"Needs DOI","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_JDOI","version":1,"data":{"key":"A_JDOI","itemType":"attachment","parentItem":"JDOI","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		})
		flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		out, _, err := runItemsAudit(t, flags, "--missing-doi")
		if err != nil {
			t.Fatalf("audit --missing-doi --json: %v", err)
		}
		m := decodeAuditMap(t, out)
		findings := decodeAuditFindings(t, m["findings"])
		if len(findings) != 1 {
			t.Fatalf("findings = %d, want 1: %+v", len(findings), findings)
		}
		f := findings[0]
		if f.ItemKey != "JDOI" {
			t.Fatalf("finding item_key = %q, want JDOI", f.ItemKey)
		}
		if f.Kind != "missing_doi" {
			t.Fatalf("finding kind = %q, want missing_doi", f.Kind)
		}
		if f.Severity != sevHigh {
			t.Fatalf("finding severity = %q, want %q", f.Severity, sevHigh)
		}
		if !f.Autofixable {
			t.Fatalf("finding autofixable = false, want true")
		}
		if f.RecommendedAction == nil || f.RecommendedAction.Command != "zotio items enrich --missing-doi --keys-from -" {
			t.Fatalf("finding action = %+v, want command %q", f.RecommendedAction, "zotio items enrich --missing-doi --keys-from -")
		}
		if f.Source.Kind != "local" {
			t.Fatalf("finding source = %q, want local", f.Source.Kind)
		}
		// Also assert the row carries evidence fields via the Finding evidence.
		rows := decodeAuditSlice(t, m["missing_doi"])
		if len(rows) != 1 || sqlStringValue(rows[0]["key"]) != "JDOI" {
			t.Fatalf("row key = %v, want JDOI", rows)
		}

		// missing_citation now routes to a fixer, like every peer content check.
		auditIsolateEnv(t, "")
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"CCLEAN","version":1,"data":{"key":"CCLEAN","itemType":"journalArticle","title":"Clean","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/clean","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_CCLEAN","version":1,"data":{"key":"A_CCLEAN","itemType":"attachment","parentItem":"CCLEAN","contentType":"application/pdf","linkMode":"imported_file","filename":"clean.pdf"}}`),
			json.RawMessage(`{"key":"CCIT","version":1,"data":{"key":"CCIT","itemType":"journalArticle","title":"Needs Citation","date":"2020","publicationTitle":"J","DOI":"10/ccit","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_CCIT","version":1,"data":{"key":"A_CCIT","itemType":"attachment","parentItem":"CCIT","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		})
		flags2 := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		out2, _, err := runItemsAudit(t, flags2, "--missing-citation")
		if err != nil {
			t.Fatalf("audit --missing-citation --json: %v", err)
		}
		m2 := decodeAuditMap(t, out2)
		f2 := decodeAuditFindings(t, m2["findings"])
		if len(f2) != 1 {
			t.Fatalf("citation findings = %d, want 1", len(f2))
		}
		if f2[0].RecommendedAction == nil || f2[0].RecommendedAction.Command != "zotio items enrich --missing-citation --keys-from -" {
			t.Fatalf("citation finding action = %+v, want the enrich fixer command", f2[0].RecommendedAction)
		}
		if f2[0].RecommendedAction.Text != "" {
			t.Fatalf("citation finding should have Command not Text, got %+v", f2[0].RecommendedAction)
		}
		if !f2[0].Autofixable {
			t.Fatalf("citation finding autofixable = false, want true now that a fixer exists")
		}
	})

	t.Run("severity_assignment", func(t *testing.T) {
		auditIsolateEnv(t, "")
		// High: missing_doi ; Info: missing_abstract — same store, different flags.
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"SEVDOI","version":1,"data":{"key":"SEVDOI","itemType":"journalArticle","title":"High DOI","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_SEVDOI","version":1,"data":{"key":"A_SEVDOI","itemType":"attachment","parentItem":"SEVDOI","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
			json.RawMessage(`{"key":"SEVABS","version":1,"data":{"key":"SEVABS","itemType":"journalArticle","title":"Info Abstract","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/sevabs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_SEVABS","version":1,"data":{"key":"A_SEVABS","itemType":"attachment","parentItem":"SEVABS","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		})
		// High check
		flagsHigh := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		outHigh, _, err := runItemsAudit(t, flagsHigh, "--missing-doi")
		if err != nil {
			t.Fatalf("missing-doi: %v", err)
		}
		fHigh := decodeAuditFindings(t, decodeAuditMap(t, outHigh)["findings"])
		if len(fHigh) != 1 || fHigh[0].Severity != sevHigh {
			t.Fatalf("missing_doi severity = %q, want %q", fHigh[0].Severity, sevHigh)
		}
		if fHigh[0].Kind != "missing_doi" {
			t.Fatalf("missing_doi kind = %q", fHigh[0].Kind)
		}
		// Info check
		flagsInfo := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		outInfo, _, err := runItemsAudit(t, flagsInfo, "--missing-abstract")
		if err != nil {
			t.Fatalf("missing-abstract: %v", err)
		}
		fInfo := decodeAuditFindings(t, decodeAuditMap(t, outInfo)["findings"])
		if len(fInfo) != 1 || fInfo[0].Severity != sevInfo {
			t.Fatalf("missing_abstract severity = %q, want %q", fInfo[0].Severity, sevInfo)
		}
		// Also verify via direct helper for the two kinds.
		if got := itemsAuditFindingSeverity("missing_doi"); got != sevHigh {
			t.Fatalf("itemsAuditFindingSeverity(missing_doi) = %q, want %q", got, sevHigh)
		}
		if got := itemsAuditFindingSeverity("missing_abstract"); got != sevInfo {
			t.Fatalf("itemsAuditFindingSeverity(missing_abstract) = %q, want %q", got, sevInfo)
		}
	})

	t.Run("verify_files", func(t *testing.T) {
		t.Run("broken_attachment_missing_file", func(t *testing.T) {
			brokenPath := filepath.Join(t.TempDir(), "does-not-exist.pdf")
			// Ensure it really does not exist.
			_ = os.Remove(brokenPath)
			fileMap := map[string]string{
				"BAD1": "file://" + brokenPath,
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/items") {
					fmt.Fprint(w, `[]`)
					return
				}
				parts := strings.Split(r.URL.Path, "/")
				var key string
				for i, p := range parts {
					if p == "items" && i+1 < len(parts) {
						key = parts[i+1]
						break
					}
				}
				if u, ok := fileMap[key]; ok {
					fmt.Fprint(w, u)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)
			auditIsolateEnv(t, "http://localhost:23119/api/users/0")
			auditSeedDB(t, []json.RawMessage{
				// The parent carries a DOI so the finding's fixer is
				// resolvable: the audit path must reach the same verdict as
				// library health for the same data.
				json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1","DOI":"10.1/p1"}}`),
				json.RawMessage(`{"key":"BAD1","version":1,"data":{"key":"BAD1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"bad.pdf"}}`),
			})
			flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
			c, clientErr := flags.newClient()
			if clientErr != nil {
				t.Fatalf("new client: %v", clientErr)
			}
			redirectAuditLocalAPI(t, srv, c)
			out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
			if err != nil {
				t.Fatalf("verify-files broken: %v", err)
			}
			var payload struct {
				Checked  int              `json:"checked"`
				Broken   []map[string]any `json:"broken"`
				Findings []Finding        `json:"findings"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("decode verify-files %q: %v", out, err)
			}
			if payload.Checked != 1 {
				t.Fatalf("checked = %d, want 1", payload.Checked)
			}
			if len(payload.Broken) != 1 {
				t.Fatalf("broken = %d, want 1: %+v", len(payload.Broken), payload.Broken)
			}
			if len(payload.Findings) != 1 {
				t.Fatalf("findings = %d, want 1: %+v", len(payload.Findings), payload.Findings)
			}
			f := payload.Findings[0]
			if f.Kind != "broken_attachment_file" {
				t.Fatalf("finding kind = %q, want broken_attachment_file", f.Kind)
			}
			if f.Severity != sevCritical {
				t.Fatalf("finding severity = %q, want %q", f.Severity, sevCritical)
			}
			// The fixer consumes item_key through --keys-from, which selects
			// item cohorts, so the finding names the PARENT and keeps the
			// attachment key as evidence for a human re-link.
			if f.ItemKey != "P1" {
				t.Fatalf("finding item_key = %q, want the parent P1", f.ItemKey)
			}
			if got := fmt.Sprintf("%v", f.Evidence["attachment"]); got != "BAD1" {
				t.Fatalf("evidence attachment = %q, want BAD1", got)
			}
			if got := fmt.Sprintf("%v", payload.Broken[0]["reason"]); got != "missing" {
				t.Fatalf("broken reason = %q, want missing", got)
			}
			// Both producers of this finding kind must agree on the fixer.
			// The audit path built its rows by hand and dropped parent_doi,
			// so every DOI-bearing broken attachment was reported manual
			// while the identical health finding carried the command.
			if f.RecommendedAction == nil || f.RecommendedAction.Command == "" {
				t.Errorf("action = %+v, want the repair command: P1 has a DOI", f.RecommendedAction)
			}
			// Also directly exercise brokenAttachmentFindings and attachmentFileStatus helpers.
			broken := []map[string]any{{"key": "BAD1", "parent": "P1", "name": "bad.pdf", "path": brokenPath, "reason": "missing"}}
			findings := brokenAttachmentFindings(broken)
			if len(findings) != 1 || findings[0].Severity != sevCritical {
				t.Fatalf("brokenAttachmentFindings = %+v, want one critical", findings)
			}
		})

		t.Run("verify_files_local_headers", func(t *testing.T) {
			dir := t.TempDir()
			fileMap := map[string]string{"DIR1": "file://" + dir}
			for key, body := range map[string]string{
				"GOOD1":  "\n%PDF-1.7\n%%EOF\n",
				"EMPTY1": "",
				"HTML1":  "<html>Sign in</html>",
			} {
				path := filepath.Join(dir, key+".pdf")
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				fileMap[key] = "file://" + path
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/items") {
					fmt.Fprint(w, `[]`)
					return
				}
				parts := strings.Split(r.URL.Path, "/")
				var key string
				for i, p := range parts {
					if p == "items" && i+1 < len(parts) {
						key = parts[i+1]
						break
					}
				}
				if u, ok := fileMap[key]; ok {
					fmt.Fprint(w, u)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)
			auditIsolateEnv(t, "http://localhost:23119/api/users/0")
			var rows []json.RawMessage
			for key := range fileMap {
				rows = append(rows, json.RawMessage(fmt.Sprintf(`{"key":%[1]q,"version":1,"data":{"key":%[1]q,"itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file"}}`, key)))
			}
			auditSeedDB(t, rows)
			flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
			c, clientErr := flags.newClient()
			if clientErr != nil {
				t.Fatalf("new client: %v", clientErr)
			}
			redirectAuditLocalAPI(t, srv, c)
			out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
			if err != nil {
				t.Fatalf("verify-files good: %v", err)
			}
			var payload struct {
				Checked  int              `json:"checked"`
				Broken   []map[string]any `json:"broken"`
				Findings []Finding        `json:"findings"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("decode verify-files %q: %v", out, err)
			}
			want := map[string]string{"DIR1": "not-a-file", "EMPTY1": "empty", "HTML1": "not-a-pdf"}
			if payload.Checked != len(fileMap) || len(payload.Broken) != len(want) || len(payload.Findings) != len(want) {
				t.Fatalf("unexpected verification report: %s", out)
			}
			for _, row := range payload.Broken {
				key := sqlStringValue(row["key"])
				if reason, ok := want[key]; !ok || row["reason"] != reason {
					t.Fatalf("unexpected broken attachment: %+v", row)
				}
				delete(want, key)
			}
		})
	})

	t.Run("human_summary_and_exit_code", func(t *testing.T) {
		// Clean library should exit 0 and report Scope line.
		auditIsolateEnv(t, "")
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"HCLEAN","version":1,"data":{"key":"HCLEAN","itemType":"journalArticle","title":"Clean","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/clean","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			json.RawMessage(`{"key":"A_HCLEAN","version":1,"data":{"key":"A_HCLEAN","itemType":"attachment","parentItem":"HCLEAN","contentType":"application/pdf","linkMode":"imported_file","filename":"clean.pdf"}}`),
		})
		flagsClean := &rootFlags{timeout: 2 * time.Second}
		outClean, stderrClean, errClean := runItemsAudit(t, flagsClean)
		cleanExitCode := 0
		if errClean != nil {
			cleanExitCode = ExitCode(errClean)
		}
		if cleanExitCode != 0 {
			t.Fatalf("clean exit code = %d, want 0: %v; stdout=%q stderr=%q", cleanExitCode, errClean, outClean, stderrClean)
		}
		var cleanSum itemsAuditSummary
		if err := json.Unmarshal([]byte(outClean), &cleanSum); err != nil {
			t.Fatalf("clean piped output %q is not the JSON summary: %v", outClean, err)
		}
		if cleanSum.TopLevelItems != 1 || cleanSum.MissingPDF != 0 {
			t.Fatalf("clean summary = %+v, want 1 item and no missing PDF", cleanSum)
		}

		// Library with findings should still exit 0 but human output reflects counts >0.
		auditIsolateEnv(t, "")
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"HDIRTY","version":1,"data":{"key":"HDIRTY","itemType":"journalArticle","title":"Dirty","creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10/dirty","abstractNote":"abs","tags":[{"tag":"t"}]}}`),
			// No attachment on purpose => missing_pdf count should be 1.
		})
		flagsDirty := &rootFlags{timeout: 2 * time.Second}
		outDirty, stderrDirty, errDirty := runItemsAudit(t, flagsDirty)
		dirtyExitCode := 0
		if errDirty != nil {
			dirtyExitCode = ExitCode(errDirty)
		}
		if dirtyExitCode != 0 {
			t.Fatalf("dirty exit code = %d, want 0: %v; stdout=%q stderr=%q", dirtyExitCode, errDirty, outDirty, stderrDirty)
		}
		var dirtySum itemsAuditSummary
		if err := json.Unmarshal([]byte(outDirty), &dirtySum); err != nil {
			t.Fatalf("dirty piped output %q is not the JSON summary: %v", outDirty, err)
		}
		if dirtySum.MissingPDF != 1 {
			t.Fatalf("dirty summary missing_pdf = %d, want 1", dirtySum.MissingPDF)
		}
		// JSON summary for dirty should show missing_pdf 1.
		auditIsolateEnv(t, "")
		auditSeedDB(t, []json.RawMessage{
			json.RawMessage(`{"key":"HDIRTY2","version":1,"data":{"key":"HDIRTY2","itemType":"journalArticle","title":"Dirty2"}}`),
		})
		flagsJSON := &rootFlags{asJSON: true, timeout: 2 * time.Second}
		outJSON, _, err := runItemsAudit(t, flagsJSON)
		if err != nil {
			t.Fatalf("dirty JSON: %v", err)
		}
		var sum itemsAuditSummary
		if err := json.Unmarshal([]byte(outJSON), &sum); err != nil {
			t.Fatalf("decode dirty summary %q: %v", outJSON, err)
		}
		if sum.MissingPDF == 0 {
			t.Fatalf("dirty summary missing_pdf = %d, want >0", sum.MissingPDF)
		}
	})
}

// scopeCohortItems is the seed the --scope adoption tests share: two items in
// the cohort, one outside it, plus a standalone note that carries the same
// collection. The note is the case the top-level predicate has to exclude, and
// OUT1 is deliberately the newest row so a LIMIT applied before the cohort
// filter would return it and hide the whole cohort.
func scopeCohortItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"IN1","version":1,"data":{"key":"IN1","itemType":"journalArticle","title":"Alpha","dateAdded":"2020-01-01T00:00:00Z","collections":["COLA"]}}`),
		json.RawMessage(`{"key":"IN2","version":1,"data":{"key":"IN2","itemType":"journalArticle","title":"Beta","dateAdded":"2020-01-02T00:00:00Z","collections":["COLA"],"tags":[{"tag":"read"}]}}`),
		json.RawMessage(`{"key":"OUT1","version":1,"data":{"key":"OUT1","itemType":"journalArticle","title":"Gamma","dateAdded":"2030-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"NOTE1","version":1,"data":{"key":"NOTE1","itemType":"note","note":"standalone","dateAdded":"2029-01-01T00:00:00Z","collections":["COLA"]}}`),
	}
}

func auditRowKeys(t *testing.T, rows []map[string]any) map[string]bool {
	t.Helper()
	keys := make(map[string]bool, len(rows))
	for _, row := range rows {
		keys[fmt.Sprint(row["key"])] = true
	}
	return keys
}

// items audit had no cohort scoping at all, so --scope has to narrow both the
// per-check lists and the default summary. A summary that kept reporting
// library-wide counters under --scope would be a silent lie about which items
// were examined.
func TestItemsAuditScopeNarrowsChecksAndSummary(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, scopeCohortItems())
	flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}

	out, _, err := runItemsAudit(t, flags, "--missing-doi", "--scope", "collection:COLA")
	if err != nil {
		t.Fatalf("scoped audit: %v", err)
	}
	rows := decodeAuditSlice(t, decodeAuditMap(t, out)["missing_doi"])
	got := auditRowKeys(t, rows)
	if len(got) != 2 || !got["IN1"] || !got["IN2"] {
		t.Fatalf("scoped missing_doi keys = %v, want {IN1, IN2}", got)
	}

	summaryOut, _, err := runItemsAudit(t, flags, "--scope", "collection:COLA")
	if err != nil {
		t.Fatalf("scoped summary: %v", err)
	}
	var summary itemsAuditSummary
	if err := json.Unmarshal([]byte(summaryOut), &summary); err != nil {
		t.Fatalf("decode scoped summary %q: %v", summaryOut, err)
	}
	if summary.TopLevelItems != 2 {
		t.Fatalf("scoped top_level_items = %d, want 2 (the cohort, not the library)", summary.TopLevelItems)
	}
	if summary.MissingDOI != 2 {
		t.Fatalf("scoped missing_doi = %d, want 2", summary.MissingDOI)
	}
	if summary.MissingTags != 1 {
		t.Fatalf("scoped missing_tags = %d, want 1 (IN2 carries a tag)", summary.MissingTags)
	}

	unscoped, _, err := runItemsAudit(t, flags)
	if err != nil {
		t.Fatalf("unscoped summary: %v", err)
	}
	var all itemsAuditSummary
	if err := json.Unmarshal([]byte(unscoped), &all); err != nil {
		t.Fatalf("decode unscoped summary %q: %v", unscoped, err)
	}
	if all.TopLevelItems != 3 {
		t.Fatalf("unscoped top_level_items = %d, want 3 (the note is not a top-level item)", all.TopLevelItems)
	}
}

// The cohort filter runs after the query, so --limit has to be applied after it
// too. OUT1 is the newest row: a SQL LIMIT 1 would spend the limit on an
// out-of-cohort item and report an empty cohort.
func TestItemsAuditScopeAppliesLimitAfterCohortFilter(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, scopeCohortItems())
	flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}

	out, _, err := runItemsAudit(t, flags, "--missing-doi", "--scope", "collection:COLA", "--limit", "1")
	if err != nil {
		t.Fatalf("scoped audit with limit: %v", err)
	}
	rows := decodeAuditSlice(t, decodeAuditMap(t, out)["missing_doi"])
	if len(rows) != 1 {
		t.Fatalf("scoped rows = %d, want exactly 1", len(rows))
	}
	if key := fmt.Sprint(rows[0]["key"]); key != "IN1" && key != "IN2" {
		t.Fatalf("scoped row key = %q, want a cohort member", key)
	}
}

type scopeAdopter struct {
	capability string
	build      func(*rootFlags) *cobra.Command
	args       func(scope string) []string
}

// scopeAdopters is every command this change taught the shared grammar. The
// tests below drive all four through one expression, so a per-command
// reimplementation of the resolver would surface as a different parse error or
// a different refusal.
func scopeAdopters(vault string) []scopeAdopter {
	return []scopeAdopter{
		{"items audit", newItemsAuditCmd, func(scope string) []string {
			return []string{"--missing-doi", "--scope", scope}
		}},
		{"items enrich", newItemsEnrichCmd, func(scope string) []string {
			return []string{"--missing-doi", "--scope", scope}
		}},
		{"items summarize", newItemsSummarizeCmd, func(scope string) []string {
			return []string{"--scope", scope}
		}},
		{"vault sync", newVaultSyncCmd, func(scope string) []string {
			return []string{"--vault", vault, "--scope", scope}
		}},
	}
}

func runScopeAdopter(t *testing.T, build func(*rootFlags) *cobra.Command, flags *rootFlags, args []string) (string, error) {
	t.Helper()
	cmd := build(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// Every adopter must reject an unknown scope type with the one message
// parseScopeSpec produces. A command that parsed the expression itself would
// word this differently, or accept it.
func TestScopeAdoptersShareOneGrammar(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, scopeCohortItems())
	vault := filepath.Join(t.TempDir(), "vault")

	for _, adopter := range scopeAdopters(vault) {
		t.Run(adopter.capability, func(t *testing.T) {
			_, err := runScopeAdopter(t, adopter.build, &rootFlags{asJSON: true, timeout: 2 * time.Second}, adopter.args("bogus:X"))
			if err == nil {
				t.Fatal("unknown scope type was accepted")
			}
			if got := ExitCode(err); got != 2 {
				t.Fatalf("ExitCode = %d, want 2 (usage)", got)
			}
			if !strings.Contains(err.Error(), `unknown scope type "bogus"`) {
				t.Fatalf("error = %q, want parseScopeSpec's message", err.Error())
			}
			// Every adopter names the accepted arms, so a typo is fixable.
			if !strings.Contains(err.Error(), "collection:KEY") || !strings.Contains(err.Error(), "saved-search:KEY") {
				t.Fatalf("error = %q, want the valid scope arms listed", err.Error())
			}
		})
	}
}

// saved-search:KEY is evaluated by Zotero and has no local mirror, so every
// adopter must refuse with the precondition_unmet envelope rather than treat
// the empty local result as "no items matched".
func TestScopeAdoptersRefuseSavedSearchWithoutLiveAPI(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, scopeCohortItems())
	vault := filepath.Join(t.TempDir(), "vault")

	for _, adopter := range scopeAdopters(vault) {
		t.Run(adopter.capability, func(t *testing.T) {
			out, err := runScopeAdopter(t, adopter.build, &rootFlags{asJSON: true, timeout: 2 * time.Second}, adopter.args("saved-search:SS1"))
			if err == nil {
				t.Fatal("saved-search scope resolved without the live local API")
			}
			if got := ExitCode(err); got != 9 {
				t.Fatalf("ExitCode = %d, want 9 (precondition)", got)
			}
			var env preconditionUnmetEnvelope
			if derr := json.Unmarshal([]byte(out), &env); derr != nil {
				t.Fatalf("decode envelope %q: %v", out, derr)
			}
			if env.Kind != "precondition_unmet" {
				t.Fatalf("kind = %q, want precondition_unmet", env.Kind)
			}
			if env.Precondition != preconditionLiveLocalAPI {
				t.Fatalf("precondition = %q, want %s", env.Precondition, preconditionLiveLocalAPI)
			}
			if env.Capability != adopter.capability {
				t.Fatalf("capability = %q, want %q", env.Capability, adopter.capability)
			}
			if len(env.Remediation) == 0 || !env.RetryAfterRemediation {
				t.Fatalf("envelope = %+v, want actionable remediation", env)
			}
		})
	}
}

// --scope narrows --verify-files to the PDF children of the cohort's items and to
// the PDFs it selects themselves. Ignoring the cohort would stat every
// attachment in the library through the live client after the operator asked
// for one collection.
func TestItemsAuditVerifyFilesRespectsScope(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.pdf")
	_ = os.Remove(missing)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/items") {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, "file://"+missing)
	}))
	t.Cleanup(srv.Close)
	auditIsolateEnv(t, "http://localhost:23119/api/users/0")
	auditSeedDB(t, []json.RawMessage{
		json.RawMessage(`{"key":"PIN","version":1,"data":{"key":"PIN","itemType":"journalArticle","title":"Alpha","dateAdded":"2020-01-01T00:00:00Z","collections":["COLA"]}}`),
		json.RawMessage(`{"key":"POUT","version":1,"data":{"key":"POUT","itemType":"journalArticle","title":"Gamma","dateAdded":"2030-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"ATIN","version":1,"data":{"key":"ATIN","itemType":"attachment","parentItem":"PIN","contentType":"application/pdf","linkMode":"imported_file","filename":"in.pdf","dateAdded":"2020-01-02T00:00:00Z"}}`),
		json.RawMessage(`{"key":"ATOUT","version":1,"data":{"key":"ATOUT","itemType":"attachment","parentItem":"POUT","contentType":"application/pdf","linkMode":"imported_file","filename":"out.pdf","dateAdded":"2030-01-02T00:00:00Z"}}`),
	})
	flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
	c, clientErr := flags.newClient()
	if clientErr != nil {
		t.Fatalf("new client: %v", clientErr)
	}
	redirectAuditLocalAPI(t, srv, c)

	type payload struct {
		Checked int              `json:"checked"`
		Broken  []map[string]any `json:"broken"`
	}
	decode := func(t *testing.T, out string) payload {
		t.Helper()
		var got payload
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("decode verify-files %q: %v", out, err)
		}
		return got
	}

	unscoped, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
	if err != nil {
		t.Fatalf("unscoped verify-files: %v", err)
	}
	if got := decode(t, unscoped); got.Checked != 2 {
		t.Fatalf("unscoped checked = %d, want both attachments", got.Checked)
	}

	scoped, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{Keys: map[string]bool{"PIN": true}})
	if err != nil {
		t.Fatalf("scoped verify-files: %v", err)
	}
	got := decode(t, scoped)
	if got.Checked != 1 {
		t.Fatalf("scoped checked = %d, want only PIN's attachment", got.Checked)
	}
	if len(got.Broken) != 1 || fmt.Sprint(got.Broken[0]["key"]) != "ATIN" {
		t.Fatalf("scoped broken = %v, want ATIN only", got.Broken)
	}
}

// A scope can select a PDF itself. One without a parent used to drop out of every
// scoped run, so the gate passed over its missing file.
func TestScopedVerifyFilesChecksTheAttachmentsItSelects(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.pdf")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/items") {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, "file://"+missing)
	}))
	t.Cleanup(srv.Close)
	auditIsolateEnv(t, "http://localhost:23119/api/users/0")
	pdf := func(key, more string) json.RawMessage {
		return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"attachment","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"` + more + `}}`)
	}
	auditSeedDB(t, []json.RawMessage{
		pdf("ALONEIN2", `,"collections":["CLSCPE22"]`),
		pdf("ALONEEX2", ``),
		json.RawMessage(`{"key":"PARENT22","version":1,"data":{"key":"PARENT22","itemType":"book","title":"B"}}`),
		pdf("CHILDPD2", `,"parentItem":"PARENT22"`),
	})
	flags := &rootFlags{asJSON: true, timeout: 2 * time.Second}
	c, err := flags.newClient()
	if err != nil {
		t.Fatal(err)
	}
	redirectAuditLocalAPI(t, srv, c)
	db := auditOpenDB(t)

	for expr, want := range map[string]string{
		"collection:CLSCPE22": "ALONEIN2",
		"item:ALONEIN2":       "ALONEIN2",
		"item:CHILDPD2":       "CHILDPD2",
		"item:PARENT22":       "CHILDPD2",
	} {
		t.Run(expr, func(t *testing.T) {
			spec, err := parseScopeSpec(expr)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := resolveScope(db, spec)
			if err != nil {
				t.Fatal(err)
			}
			keys := map[string]bool{}
			for _, key := range scope.Keys {
				keys[key] = true
			}

			out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{Keys: keys})
			if err != nil {
				t.Fatal(err)
			}
			var audit struct {
				Checked int              `json:"checked"`
				Broken  []map[string]any `json:"broken"`
			}
			if err := json.Unmarshal([]byte(out), &audit); err != nil {
				t.Fatalf("decode %q: %v", out, err)
			}
			if audit.Checked != 1 || len(audit.Broken) != 1 || audit.Broken[0]["key"] != want {
				t.Errorf("items audit = %+v, want only %s checked and broken", audit, want)
			}

			hc := &healthContext{src: FindingSource{Kind: "local"}, preset: "quick", verifyFiles: true, flags: flags, scopeKeys: keys}
			findings, skip, err := runBrokenAttachmentFileWithClient(t.Context(), db, hc, c)
			if err != nil || skip != nil {
				t.Fatalf("health check: skip %+v, err %v", skip, err)
			}
			findings = filterFindingsByScope(findings, keys)
			if len(findings) != 1 || findings[0].Evidence["attachment"] != want {
				t.Errorf("library health = %+v, want only %s", findings, want)
			}
		})
	}
}

func TestItemsAuditVerifyFilesRefusesOtherChecks(t *testing.T) {
	auditIsolateEnv(t, "")
	auditSeedDB(t, []json.RawMessage{json.RawMessage(`{"key":"P1","data":{"itemType":"book"}}`)})
	for _, other := range []string{"--missing-pdf", "--missing-abstract", "--missing-doi", "--missing-tags", "--missing-citation", "--duplicate-attachment-bytes"} {
		_, _, err := runItemsAudit(t, &rootFlags{asJSON: true}, "--verify-files", other)
		if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--verify-files") || !strings.Contains(err.Error(), other) {
			t.Errorf("--verify-files %s: err = %v, want a usage error naming both flags", other, err)
		}
	}
}

func TestItemsAuditVerifyFilesHonoursOutputFlags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/items") {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, "file:///nonexistent/gone.pdf")
	}))
	t.Cleanup(srv.Close)
	auditIsolateEnv(t, "http://localhost:23119/api/users/0")
	auditSeedDB(t, []json.RawMessage{
		json.RawMessage(`{"key":"ATT","data":{"itemType":"attachment","contentType":"application/pdf","linkMode":"imported_file","filename":"gone.pdf"}}`),
	})
	run := func(flags *rootFlags) string {
		t.Helper()
		flags.timeout = 2 * time.Second
		c, err := flags.newClient()
		if err != nil {
			t.Fatal(err)
		}
		redirectAuditLocalAPI(t, srv, c)
		out, err := runItemsAuditVerifyFiles(t, flags, c, 0, scopeSelection{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := run(&rootFlags{}); !json.Valid([]byte(out)) {
		t.Errorf("piped output is not JSON: %q", out)
	}
	if out := run(&rootFlags{quiet: true}); out != "" {
		t.Errorf("--quiet printed %q", out)
	}
	records, err := csv.NewReader(strings.NewReader(run(&rootFlags{csv: true}))).ReadAll()
	if err != nil || len(records) != 2 || !slices.Contains(records[0], "key") || !slices.Contains(records[1], "ATT") {
		t.Errorf("--csv records = %v (err %v), want a header and the ATT row", records, err)
	}
	if out := run(&rootFlags{plain: true}); !strings.Contains(out, "ATT\t") && !strings.Contains(out, "\tATT") {
		t.Errorf("--plain output = %q, want a tab-separated ATT row", out)
	}
}
