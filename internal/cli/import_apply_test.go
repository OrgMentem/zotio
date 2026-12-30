// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/connector"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

func connectorAttachmentURLFromRequest(r *http.Request) (string, error) {
	var metadata struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(r.Header.Get("X-Metadata")), &metadata); err != nil {
		return "", err
	}
	return metadata.URL, nil
}

type connectorAttachmentTestState struct {
	mu  sync.Mutex
	url string
}

func (s *connectorAttachmentTestState) record(r *http.Request) error {
	value, err := connectorAttachmentURLFromRequest(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.url = value
	s.mu.Unlock()
	return nil
}

func (s *connectorAttachmentTestState) snapshot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url
}

func TestImportApplyPreviewPlansCreateAndLinkedAttach(t *testing.T) {
	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	env, stderr, err := runImportApplyTestCmd(t, []string{"--attach-mode", "linked-file", manifestPath})
	if err != nil {
		t.Fatalf("import apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || env.Result != nil {
		t.Fatalf("env = %+v, want successful preview", env)
	}
	if env.Plan.Summary.Planned != 2 || env.Plan.Summary.NoOp != 1 || len(env.Plan.Operations) != 3 {
		t.Fatalf("plan = %+v, ops=%+v; want two planned ops and one duplicate no-op", env.Plan.Summary, env.Plan.Operations)
	}
	if env.Plan.Operations[0].Kind != "import_create" || env.Plan.Operations[1].Kind != "import_attach" || env.Plan.Operations[2].Kind != "import_duplicate" {
		t.Fatalf("operations = %+v; want create, attach, duplicate", env.Plan.Operations)
	}
}

func TestImportApplyDefaultAttachModeNoneMakesAttachNoOp(t *testing.T) {
	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	env, stderr, err := runImportApplyTestCmd(t, []string{manifestPath})
	if err != nil {
		t.Fatalf("import apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || env.Result != nil {
		t.Fatalf("env = %+v, want successful preview", env)
	}
	if env.Plan.Summary.Planned != 1 || env.Plan.Summary.NoOp != 2 || len(env.Plan.Operations) != 3 {
		t.Fatalf("plan = %+v, ops=%+v; want create planned plus attach and duplicate no-ops", env.Plan.Summary, env.Plan.Operations)
	}
	attach, duplicate := env.Plan.Operations[1], env.Plan.Operations[2]
	if attach.Kind != "import_attach" || attach.Key != "MATCH1" || len(attach.Changes) != 0 ||
		duplicate.Kind != "import_duplicate" || duplicate.Key != "DUP1" || len(duplicate.Changes) != 0 {
		t.Fatalf("attach=%+v duplicate=%+v, want explicit no-ops", attach, duplicate)
	}
}

func TestImportApplyDuplicateIsAuditableNoOp(t *testing.T) {
	manifest := importApplyTestManifest()
	manifest.Entries = manifest.Entries[2:]
	manifestPath := writeImportApplyTestManifest(t, manifest)
	env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, via: "web", yes: true, maxChanges: -1}, []string{manifestPath})
	if err != nil {
		t.Fatalf("duplicate apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.NoOp != 1 || env.Result.Summary.Applied != 0 {
		t.Fatalf("env = %+v, want one applied duplicate no-op", env)
	}
	if len(env.Result.Items) != 1 || env.Result.Items[0].Key != "DUP1" || env.Result.Items[0].Status != "no_op" {
		t.Fatalf("items = %+v, want duplicate parent no-op", env.Result.Items)
	}
}

func TestImportApplyStoredPreviewSupportsWebCreates(t *testing.T) {
	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, via: "web", maxChanges: -1}, []string{"--attach-mode", "stored", manifestPath})
	if err != nil {
		t.Fatalf("stored Web preview: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || env.Plan.Summary.Planned != 2 {
		t.Fatalf("env = %+v, want two-operation stored Web preview", env)
	}
}

// A stored manifest with only attach entries needs the Web API, not the connector.
func TestImportApplyStoredAttachOnlyManifestSkipsConnector(t *testing.T) {
	manifest := importApplyTestManifest()
	entries := manifest.Entries[:0]
	for _, entry := range manifest.Entries {
		if entry.Action == "attach" {
			entries = append(entries, entry)
		}
	}
	manifest.Entries = entries
	manifestPath := writeImportApplyTestManifest(t, manifest)
	env, stderr, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, via: "web", maxChanges: -1}, []string{"--attach-mode", "stored", manifestPath})
	if err != nil {
		t.Fatalf("stored attach-only preview: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Kind != "import_attach" {
		t.Fatalf("env = %+v ops=%+v, want one previewed import_attach op", env, env.Plan.Operations)
	}
}
func TestManifestUnidentifiedDefaultsToRecognize(t *testing.T) {
	if got := manifestActionForStatus("unidentified"); got != "recognize" {
		t.Fatalf("manifestActionForStatus(unidentified) = %q, want recognize", got)
	}
}

func TestImportApplyRecognizeRequiresConnector(t *testing.T) {
	manifest := importApplyTestManifest()
	manifest.Entries = []importManifestEntry{{
		Path:   writeUploadFixture(t, "unknown.pdf", []byte("%PDF-1.4\nunknown\n%%EOF")),
		Action: "recognize",
		Status: "resolved",
		Title:  "Unknown PDF",
	}}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	_, _, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, via: "web", maxChanges: -1}, []string{manifestPath})
	if err == nil || !strings.Contains(err.Error(), "action recognize requires the desktop connector") {
		t.Fatalf("err = %v, want recognize connector precondition error", err)
	}
}

func TestImportApplyRecognizePlansImportPDF(t *testing.T) {
	oldPing := connectorPing
	defer func() { connectorPing = oldPing }()
	connectorPing = func(ctx context.Context, c *connector.Client) error { return nil }

	manifest := importApplyTestManifest()
	manifest.Entries = []importManifestEntry{{
		Path:   writeUploadFixture(t, "unknown.pdf", []byte("%PDF-1.4\nunknown\n%%EOF")),
		Action: "recognize",
		Status: "resolved",
		Title:  "Unknown PDF",
	}}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{asJSON: true, via: "connector", configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), maxChanges: -1}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{manifestPath})
	if err != nil {
		t.Fatalf("import apply recognize preview: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Kind != "import_pdf" {
		t.Fatalf("env = %+v ops=%+v, want one import_pdf preview op", env, env.Plan.Operations)
	}
}

func TestImportApplyStoredPreviewPlansConnectorCreateAndWebAttach(t *testing.T) {
	oldPing := connectorPing
	defer func() { connectorPing = oldPing }()
	connectorPing = func(ctx context.Context, c *connector.Client) error { return nil }

	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	flags := &rootFlags{asJSON: true, via: "connector", configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), maxChanges: -1}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err != nil {
		t.Fatalf("import apply stored preview: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || env.Result != nil {
		t.Fatalf("env = %+v, want successful stored preview", env)
	}
	if env.Plan.Summary.Planned != 2 || env.Plan.Summary.NoOp != 1 || len(env.Plan.Operations) != 3 {
		t.Fatalf("plan = %+v, ops=%+v; want connector create, web-upload attach, and duplicate no-op", env.Plan.Summary, env.Plan.Operations)
	}
}

func TestImportApplyStoredWebCreateAppliesParentAndAttachment(t *testing.T) {
	fastRetryBackoff(t)
	fake := newFakeZoteroUpload(t, "")
	pdf := writeUploadFixture(t, "created-paper.pdf", []byte("%PDF-1.4\ncreated\n%%EOF"))
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Created Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Created Paper", "DOI": "10.1002/example"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, fake.srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err != nil {
		t.Fatalf("stored Web create apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Summary.Failed != 0 {
		t.Fatalf("env = %+v, want one applied create+attachment operation", env)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["parent_key"] != "PARENTAB" || reason["attachment_key"] != "ATT1" {
		t.Fatalf("reason = %#v, want returned parent and attachment keys", env.Result.Items[0].Reason)
	}
	creates, uploads, registers := fake.snapshot()
	if fake.parentSnapshot() != 1 || creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("traffic parent=%d attachment=%d upload=%d register=%d, want 1 each", fake.parentSnapshot(), creates, uploads, registers)
	}

	child := fake.findChild("ATT1")
	if child == nil || child.Title != filepath.Base(pdf) {
		var got string
		if child != nil {
			got = child.Title
		}
		t.Fatalf("stored Web attachment title = %q, want filename %q", got, filepath.Base(pdf))
	}
}

func TestImportApplyStoredConnectorCreatePreservesUnresolvedSaveItemsEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	listener, err := net.Listen("tcp", "127.0.0.1:23119")
	if err != nil {
		t.Skipf("port 23119 is unavailable: %v", err)
	}
	var saveItems, saveAttachments int
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			w.WriteHeader(http.StatusOK)
		case "/connector/getSelectedCollection", "/connector/updateSession":
			serveConnectorLibraryRootFixture(t, w, r)
		case "/connector/saveItems":
			saveItems++
			http.Error(w, "simulated post-commit connector failure", http.StatusInternalServerError)
		case "/connector/saveAttachment":
			saveAttachments++
			w.WriteHeader(http.StatusCreated)
		case "/api/users/0/items/top":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	pdf := writeUploadFixture(t, "unresolved-parent.pdf", []byte("%PDF-1.4\nunresolved\n%%EOF"))
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Unresolved Parent",
			Item: map[string]any{"itemType": "journalArticle", "title": "Unresolved Parent"},
		}},
	})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil || env.Result == nil || env.Result.Summary.Conflicts != 1 {
		t.Fatalf("unresolved SaveItems result = %+v err=%v, want one committed conflict", env, err)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["committed"] != true || reason["session"] == "" ||
		reason["connector_key"] == "" || reason["title"] != "Unresolved Parent" {
		t.Fatalf("reason = %#v, want recoverable connector evidence", env.Result.Items[0].Reason)
	}
	if _, guessed := reason["parent_key"]; guessed || saveItems != 1 || saveAttachments != 0 {
		t.Fatalf("reason=%#v writes=%d/%d, want no guessed key or automatic retry", reason, saveItems, saveAttachments)
	}
	entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(entries) != 1 || entries[0].Ops[0].Status != "conflict" {
		t.Fatalf("journal=%+v err=%v, want unresolved committed write recorded", entries, listErr)
	}
}

func TestImportApplyStoredConnectorCreateRejectsPreexistingSamePDF(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:23119")
	if err != nil {
		t.Skipf("port 23119 is unavailable: %v", err)
	}
	oldRecoveryWindow := connectorCreateRecoveryWindow
	oldRecoveryInterval := connectorCreateRecoveryInterval
	oldVisibilityTimeout := storedConnectorRecoveryTimeout
	oldReparentInterval := connectorReparentPollInterval
	connectorCreateRecoveryWindow = 0
	connectorCreateRecoveryInterval = time.Millisecond
	storedConnectorRecoveryTimeout = 0
	connectorReparentPollInterval = time.Millisecond
	t.Cleanup(func() {
		connectorCreateRecoveryWindow = oldRecoveryWindow
		connectorCreateRecoveryInterval = oldRecoveryInterval
		storedConnectorRecoveryTimeout = oldVisibilityTimeout
		connectorReparentPollInterval = oldReparentInterval
	})
	var saveItems, saveAttachments int
	// An earlier import of this very PDF: same title, type, bytes and URL.
	var wantMD5, earlierURL string
	attachmentState := &connectorAttachmentTestState{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			w.WriteHeader(http.StatusOK)
		case "/connector/getSelectedCollection", "/connector/updateSession":
			serveConnectorLibraryRootFixture(t, w, r)
		case "/connector/saveItems":
			saveItems++
			w.WriteHeader(http.StatusCreated)
		case "/connector/saveAttachment":
			saveAttachments++
			w.WriteHeader(http.StatusCreated)
			if err := attachmentState.record(r); err != nil {
				t.Errorf("record connector attachment URL: %v", err)
			}
		case "/api/users/0/items":
			w.Header().Set("Last-Modified-Version", "1")
			_ = json.NewEncoder(w).Encode([]any{})
		case "/api/users/0/items/top":
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"key": "STALE123", "title": "Same PDF Paper",
				"itemType": "journalArticle", "dateAdded": time.Now().UTC().Format(time.RFC3339),
			}})
		case "/api/users/0/items/STALE123/children":
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"key": "OLDPDF23", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": earlierURL,
				},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	pdf := writeUploadFixture(t, "same-paper.pdf", []byte("%PDF-1.4\nsame\n%%EOF"))
	wantMD5, err = fileMD5(pdf)
	if err != nil {
		t.Fatal(err)
	}
	earlierURL = localFileURL(pdf)
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Same PDF Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Same PDF Paper"},
		}},
	})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil || env.Result == nil || env.Result.Summary.Conflicts != 1 {
		t.Fatalf("same-PDF stale parent result = %+v err=%v, want one conflict", env, err)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["parent_matches"] != float64(0) || reason["file_matches"] != float64(0) {
		t.Fatalf("reason = %#v, want the earlier identical import excluded as present before the save", env.Result.Items[0].Reason)
	}
	if _, guessed := reason["parent_key"]; guessed || saveItems != 1 || saveAttachments != 1 {
		t.Fatalf("reason=%#v writes=%d/%d, want no stale key and one committed write", reason, saveItems, saveAttachments)
	}
	sentURL, _ := reason["attachment_url"].(string)
	if got := attachmentState.snapshot(); sentURL == "" || got != sentURL || strings.Contains(got, "#") {
		t.Fatalf("saved URL=%q evidence=%q, want the unmarked source URL retained as evidence", got, sentURL)
	}
}

func TestImportApplyStoredConnectorCreateRefusesAmbiguousParent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	listener, err := net.Listen("tcp", "127.0.0.1:23119")
	if err != nil {
		t.Skipf("port 23119 is unavailable: %v", err)
	}
	oldRecoveryWindow := connectorCreateRecoveryWindow
	oldRecoveryInterval := connectorCreateRecoveryInterval
	connectorCreateRecoveryWindow = 0
	connectorCreateRecoveryInterval = time.Millisecond
	t.Cleanup(func() {
		connectorCreateRecoveryWindow = oldRecoveryWindow
		connectorCreateRecoveryInterval = oldRecoveryInterval
	})
	var saveItemRequests, saveAttachmentRequests int
	var wantMD5 string
	attachmentState := &connectorAttachmentTestState{}
	connectorServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			w.WriteHeader(http.StatusOK)
		case "/connector/getSelectedCollection", "/connector/updateSession":
			serveConnectorLibraryRootFixture(t, w, r)
		case "/connector/saveItems":
			saveItemRequests++
			w.WriteHeader(http.StatusCreated)
		case "/connector/saveAttachment":
			saveAttachmentRequests++
			w.WriteHeader(http.StatusCreated)
			if err := attachmentState.record(r); err != nil {
				t.Errorf("record connector attachment URL: %v", err)
			}
		case "/api/users/0/items":
			w.Header().Set("Last-Modified-Version", "1")
			_ = json.NewEncoder(w).Encode([]any{})
		case "/api/users/0/items/top":
			if saveAttachmentRequests == 0 {
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			added := time.Now().UTC().Format(time.RFC3339)
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"key": "PARENT23", "title": "Ambiguous Paper", "itemType": "journalArticle", "dateAdded": added},
				map[string]any{"key": "PARENT24", "title": "Ambiguous Paper", "itemType": "journalArticle", "dateAdded": added},
			})
		case "/api/users/0/items/PARENT23/children":
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"key": "ATTACH23", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": attachmentState.snapshot(),
				},
			}})
		case "/api/users/0/items/PARENT24/children":
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"key": "ATTACH24", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": attachmentState.snapshot(),
				},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	connectorServer.Listener = listener
	connectorServer.Start()
	t.Cleanup(connectorServer.Close)

	pdf := writeUploadFixture(t, "ambiguous-paper.pdf", []byte("%PDF-1.4\nambiguous\n%%EOF"))
	wantMD5, err = fileMD5(pdf)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Ambiguous Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Ambiguous Paper"},
		}},
	})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil {
		t.Fatalf("ambiguous stored connector apply succeeded: %+v", env)
	}
	if env.Result == nil || env.Result.Summary.Conflicts != 1 || len(env.Result.Items) != 1 {
		t.Fatalf("env = %+v, want one connector conflict", env)
	}
	item := env.Result.Items[0]
	reason, ok := item.Reason.(map[string]any)
	if !ok || item.Status != "conflict" ||
		reason["recovery_target"] != "parent_attachment_keys" ||
		reason["parent_matches"] != float64(2) || reason["file_matches"] != float64(2) ||
		reason["committed"] != true || reason["title"] != "Ambiguous Paper" ||
		reason["session"] == "" || reason["connector_key"] == "" {
		t.Fatalf("item = %+v, want committed ambiguous key-recovery conflict", item)
	}
	if _, returned := reason["parent_key"]; returned || saveItemRequests != 1 || saveAttachmentRequests != 1 {
		t.Fatalf("reason=%#v requests saveItems=%d saveAttachment=%d, want no guessed key and one write each",
			reason, saveItemRequests, saveAttachmentRequests)
	}
	entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil {
		t.Fatalf("list committed conflict journal: %v", listErr)
	}
	if len(entries) != 1 || len(entries[0].Ops) != 1 || entries[0].Ops[0].Status != "conflict" {
		t.Fatalf("journal = %+v, want one committed conflict operation", entries)
	}
	journalReason, ok := entries[0].Ops[0].Reason.(map[string]any)
	sentURL := attachmentState.snapshot()
	if !ok || journalReason["title"] != "Ambiguous Paper" || journalReason["session"] == "" ||
		journalReason["connector_key"] == "" || journalReason["committed"] != true ||
		journalReason["attachment_url"] != sentURL {
		t.Fatalf("journal reason = %#v, want recoverable committed-write evidence", entries[0].Ops[0].Reason)
	}
	if reason["attachment_url"] != sentURL || sentURL == "" || strings.Contains(sentURL, "#") {
		t.Fatalf("saved URL=%q evidence=%v, want the unmarked source URL retained as evidence", sentURL, reason["attachment_url"])
	}
}

// A stored create commits the parent before it uploads the file, and nothing
// rolls that back. When the upload then fails, the operator is left with an
// item that has no file, so the failure must hand back enough to find it.
// Previously this returned a bare {"parent_key": ...} map, which the human
// renderer printed as a Go map literal with no explanation.
//
// This exercises the real apply path against the fake Zotero Web API, so it
// runs everywhere — unlike the connector-route sibling, which needs port 23119
// and skips on any machine where Zotero desktop is running.
func TestImportApplyStoredWebCreateReportsOrphanedParentOnUploadFailure(t *testing.T) {
	fake := newFakeZoteroUpload(t, "")
	fake.quotaOnAuth = true // 413 at upload authorization, after the parent exists
	pdf := writeUploadFixture(t, "orphan's $(echo INJECTED) paper.pdf", []byte("%PDF-1.4\norphan\n%%EOF"))
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Orphan Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Orphan Paper"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, fake.srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil {
		t.Fatalf("upload failure after parent create succeeded; env=%+v stderr=%s", env, stderr)
	}
	// The premise: the parent really was committed, so this is an orphan and
	// not a clean no-op.
	if got := fake.parentSnapshot(); got != 1 {
		t.Fatalf("parent create requests = %d, want 1; the fixture no longer reproduces an orphan", got)
	}
	if env.Result == nil || len(env.Result.Items) != 1 {
		t.Fatalf("env = %+v, want one failed result", env)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok {
		t.Fatalf("reason = %#v, want a structured detail map", env.Result.Items[0].Reason)
	}
	if reason["parent_key"] != "PARENTAB" {
		t.Fatalf("reason = %#v, want the created parent's key", reason)
	}
	if reason["title"] != "Orphan Paper" {
		t.Fatalf("reason = %#v, want the title to search Zotero by", reason)
	}
	message, _ := reason["message"].(string)
	if !strings.Contains(message, "file upload did not finish with a confirmed outcome") {
		t.Fatalf("message = %q, want the orphaned-parent condition stated", message)
	}
	if !strings.Contains(message, "zotio attachments add PARENTAB") {
		t.Fatalf("message = %q, want a deterministic next step", message)
	}
	// The command is pasted into a shell, which must read the path as written.
	if runtime.GOOS != "windows" {
		_, command, _ := strings.Cut(message, "zotio attachments add ")
		command, _, _ = strings.Cut(command, " --attach-mode")
		out, err := exec.Command("sh", "-c", "set -- "+command+"; printf %s \"$2\"").Output()
		if err != nil || string(out) != pdf {
			t.Fatalf("the shell reads the path as %q (err %v), want %q; message = %q", out, err, pdf, message)
		}
	}
	// reasonText prints only "message"; without it a person sees a Go map.
	if rendered := mutation.Rows(env); !strings.Contains(strings.Join(rendered, " "), "file upload did not finish with a confirmed outcome") {
		t.Fatalf("human rows = %q, want the orphan explanation rendered", rendered)
	}
}

// The connector-route integration test above needs port 23119 and therefore
// skips on any machine where Zotero desktop is running, which is most
// developer machines. This pins the evidence shape unconditionally so the
// connector contract is not defended only on CI.
func TestOrphanedConnectorParentDetailCarriesFindableEvidence(t *testing.T) {
	cause := errors.New("connector saveAttachment: HTTP 500")
	res := itemCreateResult{Via: "connector", Session: "sess-1", ConnKey: "conn-1"}

	detail := orphanedConnectorParentDetail(res, "Scanned Paper", cause)
	for key, want := range map[string]any{
		"via": "connector", "session": "sess-1", "connector_key": "conn-1", "title": "Scanned Paper",
	} {
		if detail[key] != want {
			t.Fatalf("detail[%q] = %v, want %v", key, detail[key], want)
		}
	}
	// The connector protocol returns no Zotero item key, so claiming one would
	// send the operator looking for a key that does not exist.
	if _, present := detail["parent_key"]; present {
		t.Fatalf("detail = %#v, must not invent a parent_key the connector never returned", detail)
	}
	res.WebKey = "ABCD1234"
	if _, present := orphanedConnectorParentDetail(res, "Scanned Paper", cause)["parent_key"]; present {
		t.Fatal("title-only WebKey was reported as committed parent evidence")
	}
	// The whole point of "message": reasonText prints only that key, so its
	// absence renders the failure as a bare Go map. With the integration test
	// skipped whenever Zotero holds :23119, nothing else pins it.
	msg, ok := detail["message"].(string)
	if !ok || !strings.Contains(msg, "file upload did not finish with a confirmed outcome") {
		t.Fatalf("detail[message] = %v, want the orphan sentence the human renderer prints", detail["message"])
	}
	if rendered := mutation.Rows(mutation.Envelope{Result: &mutation.Result{
		Items: []mutation.ResultItem{{Status: "failed", Reason: detail}},
	}}); !strings.Contains(strings.Join(rendered, " "), "file upload did not finish with a confirmed outcome") {
		t.Fatalf("human rows = %q, want the connector orphan explanation rendered", rendered)
	}

	// The dispatcher used by failure sites above the route switch, where the
	// route is known only from the result.
	if got := orphanedParentDetail(itemCreateResult{Via: "web", WebKey: "WEB1"}, "T", cause)["via"]; got != "web" {
		t.Fatalf("dispatch via = %v, want the web shape for a web result", got)
	}
	if got := orphanedParentDetail(itemCreateResult{Via: "connector", Session: "s"}, "T", cause)["via"]; got != "connector" {
		t.Fatalf("dispatch via = %v, want the connector shape for a connector result", got)
	}

	err := orphanedParentError("Scanned Paper", cause)
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want the underlying cause preserved for callers", err)
	}
	if !strings.Contains(err.Error(), "file upload did not finish with a confirmed outcome") {
		t.Fatalf("error = %q, want the orphan condition stated", err)
	}
}

func TestImportApplyStoredCreateRejectsMissingAttachmentBeforeParent(t *testing.T) {
	fake := newFakeZoteroUpload(t, "")
	missing := filepath.Join(t.TempDir(), "missing.pdf")
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(missing),
		Entries: []importManifestEntry{{
			Path: missing, Action: "create", Status: "resolved", Title: "Missing Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Missing Paper"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, fake.srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil {
		t.Fatalf("stored create with missing attachment succeeded; env=%+v stderr=%s", env, stderr)
	}
	if env.Result == nil || env.Result.Summary.Failed != 1 || len(env.Result.Items) != 1 ||
		!strings.Contains(fmt.Sprint(env.Result.Items[0].Reason), "reading attachment") {
		t.Fatalf("env = %+v, want a failed attachment-read result", env)
	}
	if got := fake.parentSnapshot(); got != 0 {
		t.Fatalf("parent create requests = %d, want 0", got)
	}
}

func TestImportApplyLinkedFileWebCreateReturnsParentAndAttachmentKeys(t *testing.T) {
	fake := newFakeZoteroUpload(t, "")
	pdf := writeUploadFixture(t, "linked-paper.pdf", []byte("%PDF-1.4\nlinked\n%%EOF"))
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Linked Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Linked Paper", "DOI": "10.1002/linked"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, fake.srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "linked-file", manifestPath})
	if err != nil {
		t.Fatalf("linked-file Web create apply: %v; result=%+v; stderr=%s", err, env.Result, stderr)
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Summary.Failed != 0 {
		t.Fatalf("env = %+v, want one applied create+attachment operation", env)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["parent_key"] != "PARENTAB" || reason["attachment_key"] != "ATT1" {
		t.Fatalf("reason = %#v, want returned parent and attachment keys", env.Result.Items[0].Reason)
	}
	creates, uploads, registers := fake.snapshot()
	if fake.parentSnapshot() != 1 || creates != 1 || uploads != 0 || registers != 0 {
		t.Fatalf("traffic parent=%d attachment=%d upload=%d register=%d, want parent=1 attachment=1 upload=0 register=0",
			fake.parentSnapshot(), creates, uploads, registers)
	}
}

// Regression: zotio-6b08d890f386c71b — a linked-file attachment that fails
// after the parent item is created must not report applied. The envelope is
// not OK, the item journals the created parent key for reconciliation, and a
// retry can address the parent instead of minting a duplicate.
func TestImportApplyLinkedFileWebCreateReportsFailedAttachment(t *testing.T) {
	fastRetryBackoff(t)
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	// The parent create succeeds; every attachment child POST fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case r.Method == http.MethodGet && path == "/items/new":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"itemType":"journalArticle","title":"","creators":[],"date":"","DOI":"","publicationTitle":""}`)
		case r.Method == http.MethodPost && path == "/items":
			var items []map[string]any
			if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			if items[0]["itemType"] == "attachment" {
				http.Error(w, `{"error":"parent item not found"}`, http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprint(w, `{"success":{"0":"PARENT1"}}`)
		default:
			http.Error(w, fmt.Sprintf(`{"error":"unexpected %s %s"}`, r.Method, r.URL.Path), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	pdf := writeUploadFixture(t, "linked-fail.pdf", []byte("%PDF-1.4\nlinked\n%%EOF"))
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Linked Fail",
			Item: map[string]any{"itemType": "journalArticle", "title": "Linked Fail"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "linked-file", manifestPath})
	if err == nil {
		t.Fatalf("linked-file create with failing attachment succeeded; env=%+v stderr=%s", env, stderr)
	}
	if env.OK {
		t.Fatalf("envelope OK with a failed requested attachment; env=%+v", env)
	}
	if code := ExitCode(err); code == 0 {
		t.Fatalf("exit code 0 with a failed requested attachment; err=%v", err)
	}
	if env.Result == nil || len(env.Result.Items) != 1 {
		t.Fatalf("env = %+v, want one result item", env)
	}
	item := env.Result.Items[0]
	if item.Status != "failed" {
		t.Fatalf("item status = %q, want failed (not applied)", item.Status)
	}
	if item.Key != "PARENT1" {
		t.Fatalf("item key = %q, want PARENT1 (the created parent, for reconciliation)", item.Key)
	}
	reason, ok := item.Reason.(map[string]any)
	if !ok {
		t.Fatalf("reason = %#v, want a structured detail map", item.Reason)
	}
	if reason["parent_key"] != "PARENT1" || reason["key"] != "PARENT1" {
		t.Fatalf("reason = %#v, want the created parent key under parent_key and key", reason)
	}
	if _, has := reason["attachment_error"]; !has {
		t.Fatalf("reason = %#v, want the attachment failure named", reason)
	}
	if _, has := reason["attachment_key"]; has {
		t.Fatalf("reason = %#v, must not claim an attachment key that was never created", reason)
	}
	message, _ := reason["message"].(string)
	if !strings.Contains(message, "was created") || !strings.Contains(message, "was not attached") {
		t.Fatalf("message = %q, want the created-but-unattached condition stated", message)
	}
	if rendered := mutation.Rows(env); !strings.Contains(strings.Join(rendered, " "), "was not attached") {
		t.Fatalf("human rows = %q, want the attachment failure rendered", rendered)
	}
	entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(entries) != 1 || len(entries[0].Ops) != 1 {
		t.Fatalf("journal entries = %+v, err=%v; want one recorded op", entries, listErr)
	}
	if entries[0].Ops[0].Key != "PARENT1" || entries[0].Ops[0].Status != "failed" {
		t.Fatalf("journal op = %+v, want failed op keyed on the created parent", entries[0].Ops[0])
	}
}

// A linked-file POST can commit and lose its response; reconciliation then
// finds the child this run just created. That is an applied write, not a
// pre-existing attachment, and the journal must record it.
func TestImportApplyLinkedFileAttachRecoveredAfterLostResponseIsApplied(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	var child map[string]any
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && path == "/items/MATCH1":
			_, _ = fmt.Fprint(w, `{"key":"MATCH1","version":1,"data":{"key":"MATCH1","itemType":"book"}}`)
		case r.Method == http.MethodGet && path == "/items/MATCH1/children":
			if child == nil {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"key": "ATT9", "data": child}})
		case r.Method == http.MethodPost && path == "/items":
			var items []map[string]any
			if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			posts++
			child = items[0] // committed, but the answer says the token was already used
			http.Error(w, `{"error":"write token already submitted"}`, http.StatusPreconditionFailed)
		default:
			http.Error(w, fmt.Sprintf(`{"error":"unexpected %s %s"}`, r.Method, r.URL.Path), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	pdf := writeUploadFixture(t, "recovered.pdf", []byte("%PDF-1.4\nrecovered\n%%EOF"))
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "attach", Status: "resolved", MatchedKey: "MATCH1", Title: "Recovered",
		}},
	})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "web", maxChanges: -1,
		configPath: testConfigFile(t, srv.URL+"/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "linked-file", manifestPath})
	if err != nil {
		t.Fatalf("linked-file attach apply: %v; result=%+v; stderr=%s", err, env.Result, stderr)
	}
	if posts != 1 {
		t.Fatalf("attachment POSTs = %d, want 1", posts)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Summary.NoOp != 0 || len(env.Result.Items) != 1 || env.Result.Items[0].Status != "applied" {
		t.Fatalf("result = %+v, want the recovered child reported applied, not no_op", env.Result)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["attachment_key"] != "ATT9" {
		t.Fatalf("reason = %#v, want the recovered attachment key", env.Result.Items[0].Reason)
	}
	entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(entries) != 1 || len(entries[0].Ops) != 1 || entries[0].Ops[0].Status != "applied" {
		t.Fatalf("journal entries = %+v, err=%v; want the recovered write recorded as applied", entries, listErr)
	}
}

// TestImportApplyStoredConnectorCreateReportsOrphanedParentOnAttachFailure
// covers zotio-orphan-evidence: routeCreateItem's SaveItems call commits the
// parent in Zotero desktop before SaveAttachment ever runs, and the two calls
// are not transactional (see connector.SaveAttachment's doc comment). When
// SaveAttachment then fails, the operator must be told the parent already
// exists and given evidence to find it, not a bare error.
func TestImportApplyStoredConnectorCreateReportsOrphanedParentOnAttachFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	listener, err := net.Listen("tcp", "127.0.0.1:23119")
	if err != nil {
		t.Skipf("port 23119 is unavailable: %v", err)
	}
	oldRecoveryWindow := connectorCreateRecoveryWindow
	oldRecoveryInterval := connectorCreateRecoveryInterval
	connectorCreateRecoveryWindow = 0
	connectorCreateRecoveryInterval = time.Millisecond
	t.Cleanup(func() {
		connectorCreateRecoveryWindow = oldRecoveryWindow
		connectorCreateRecoveryInterval = oldRecoveryInterval
	})
	var saveItemRequests, saveAttachmentRequests int
	attachmentState := &connectorAttachmentTestState{}
	connectorServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			w.WriteHeader(http.StatusOK)
		case "/connector/getSelectedCollection", "/connector/updateSession":
			serveConnectorLibraryRootFixture(t, w, r)
		case "/connector/saveItems":
			saveItemRequests++
			w.WriteHeader(http.StatusCreated)
		case "/connector/saveAttachment":
			saveAttachmentRequests++
			if err := attachmentState.record(r); err != nil {
				t.Errorf("record connector attachment URL: %v", err)
			}
			http.Error(w, "simulated WebDAV filing failure", http.StatusInternalServerError)
		case "/api/users/0/items":
			w.Header().Set("Last-Modified-Version", "1")
			_ = json.NewEncoder(w).Encode([]any{})
		case "/api/users/0/items/top":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	connectorServer.Listener = listener
	connectorServer.Start()
	t.Cleanup(connectorServer.Close)

	pdf := writeUploadFixture(t, "orphan-paper.pdf", []byte("%PDF-1.4\norphan\n%%EOF"))
	manifest := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Orphan Paper",
			Item: map[string]any{"itemType": "journalArticle", "title": "Orphan Paper"},
		}},
	}
	manifestPath := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err == nil {
		t.Fatalf("stored connector create with failing attach succeeded; env=%+v stderr=%s", env, stderr)
	}
	if saveItemRequests != 1 || saveAttachmentRequests != 1 {
		t.Fatalf("connector requests = saveItems:%d saveAttachment:%d, want one each", saveItemRequests, saveAttachmentRequests)
	}
	if env.Result == nil || env.Result.Summary.Conflicts != 1 || len(env.Result.Items) != 1 {
		t.Fatalf("env = %+v, want one committed conflict", env)
	}
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok {
		t.Fatalf("reason = %#v, want a detail map identifying the orphaned parent", env.Result.Items[0].Reason)
	}
	if reason["via"] != "connector" {
		t.Fatalf("reason[via] = %v, want connector", reason["via"])
	}
	session, _ := reason["session"].(string)
	connKey, _ := reason["connector_key"].(string)
	if session == "" || connKey == "" {
		t.Fatalf("reason = %#v, want non-empty connector session and connector_key", reason)
	}
	if reason["title"] != "Orphan Paper" {
		t.Fatalf("reason[title] = %v, want %q", reason["title"], "Orphan Paper")
	}
	if reason["committed"] != true || reason["attachment_url"] == nil || env.Result.Items[0].Status != "conflict" {
		t.Fatalf("reason = %#v, want committed conflict with the attachment URL", reason)
	}
	message, _ := reason["message"].(string)
	// Both routes share one orphan contract, so the sentence cannot say "in
	// Zotero desktop": that is false for the Web API route, which creates the
	// parent server-side. Locating it is the remediation's job, below.
	if !strings.Contains(message, `"Orphan Paper" was created, but the file upload did not finish with a confirmed outcome`) {
		t.Fatalf("reason[message] = %q, want it to name the created-but-unattached condition", message)
	}
	if !strings.Contains(message, "reconcile its attachments before retrying") {
		t.Fatalf("reason[message] = %q, want a deterministic next step", message)
	}
	if !strings.Contains(message, "simulated WebDAV filing failure") {
		t.Fatalf("reason[message] = %q, want the underlying connector error wrapped in", message)
	}
	sentURL, _ := reason["attachment_url"].(string)
	if got := attachmentState.snapshot(); sentURL == "" || got != sentURL || strings.Contains(got, "#") {
		t.Fatalf("saved URL=%q evidence=%q, want the unmarked source URL retained as failed-attachment evidence", got, sentURL)
	}
	entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(entries) != 1 || len(entries[0].Ops) != 1 ||
		entries[0].Ops[0].Status != "conflict" {
		t.Fatalf("journal entries = %+v, err=%v; want committed attachment conflict", entries, listErr)
	}
}

// importApplySessionFake is a desktop connector plus local API that records
// how many save sessions a run opens and which parents received files.
type importApplySessionFake struct {
	mu          sync.Mutex
	requests    int
	sessions    map[string]bool
	saveItems   int
	savedItems  int
	titleByConn map[string]string
	// created lists every parent a saveAttachment completed, oldest first. A
	// repeat import of one title is a new parent with new keys, as in Zotero.
	created   []importApplySessionParent
	failTitle string
	targets   []string
	// Exact item reads verify the permanent keys of a previous save.
	libraryID int
	itemReads int
	// onAttach runs inside saveAttachment for the named parent title.
	onAttach               func(title string)
	loseAttachmentResponse bool
	// standalone lists the sessions saveStandaloneAttachment opened; calls
	// orders recognition and filing requests as "<endpoint> <session>".
	standalone []string
	calls      []string
}

type importApplySessionParent struct {
	key, child, title, url string
}

// importApplySessionKeys are valid Zotero keys the fake assigns per title.
var importApplySessionKeys = map[string][2]string{
	"Paper A": {"PARENTAA", "ATTACHAA"},
	"Paper B": {"PARENTAB", "ATTACHAB"},
	"Paper C": {"PARENTAC", "ATTACHAC"},
}

// newSessionParent gives the nth import of title its keys: the first one the
// fixed pair above, later ones the same pair with the last character replaced
// by the nth Zotero key character, so every key stays a valid 8-character key.
func (f *importApplySessionFake) newSessionParent(title, url string) importApplySessionParent {
	keys := importApplySessionKeys[title]
	n := 0
	for _, p := range f.created {
		if p.title == title {
			n++
		}
	}
	parent := importApplySessionParent{key: keys[0], child: keys[1], title: title, url: url}
	if n > 0 {
		suffix := string(zoteroKeyAlphabet[n%len(zoteroKeyAlphabet)])
		parent.key = parent.key[:zoteroKeyLength-1] + suffix
		parent.child = parent.child[:zoteroKeyLength-1] + suffix
	}
	return parent
}

// waitAborted orders the writes of a handler that aborted its response before
// the test's reads: no response does that for them.
func (f *importApplySessionFake) waitAborted() {
	f.mu.Lock()
	defer f.mu.Unlock()
}

func startImportApplySessionFake(t *testing.T, failTitle string, md5ByTitle map[string]string) *importApplySessionFake {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:23119")
	if err != nil {
		t.Skipf("port 23119 is unavailable: %v", err)
	}
	fake := &importApplySessionFake{
		sessions: map[string]bool{}, titleByConn: map[string]string{},
		failTitle: failTitle,
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.requests++
		switch {
		case r.URL.Path == "/connector/ping":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/connector/getSelectedCollection":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"libraryID": 1, "editable": true, "filesEditable": true,
				"targets": []any{
					map[string]any{"id": "L1", "name": "My Library", "level": 0},
					map[string]any{"id": "C7", "name": "Team Review", "level": 1},
					map[string]any{"id": "C8", "name": "Other", "level": 1},
				},
			})
		case r.URL.Path == "/connector/updateSession":
			var body struct {
				SessionID string `json:"sessionID"`
				Target    string `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fake.targets = append(fake.targets, body.Target)
			fake.calls = append(fake.calls, "updateSession "+body.SessionID)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/connector/saveStandaloneAttachment":
			var metadata struct {
				SessionID string `json:"sessionID"`
			}
			if err := json.Unmarshal([]byte(r.Header.Get("X-Metadata")), &metadata); err != nil {
				t.Errorf("decode standalone metadata: %v", err)
			}
			fake.sessions[metadata.SessionID] = true
			fake.standalone = append(fake.standalone, metadata.SessionID)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"canRecognize":true}`))
		case r.URL.Path == "/connector/getRecognizedItem":
			var body struct {
				SessionID string `json:"sessionID"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fake.calls = append(fake.calls, "getRecognizedItem "+body.SessionID)
			_ = json.NewEncoder(w).Encode(map[string]string{"title": "Recognized Paper", "itemType": "journalArticle"})
		case r.URL.Path == "/api/users/0/collections":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"key": "C1", "data": map[string]any{"key": "C1", "name": "Team Review", "parentCollection": false}},
				map[string]any{"key": "C2", "data": map[string]any{"key": "C2", "name": "Other", "parentCollection": false}},
				map[string]any{"key": "ABCD2345", "data": map[string]any{"key": "ABCD2345", "name": "Team Review", "parentCollection": false}},
			})
		case r.URL.Path == "/connector/saveItems":
			var body struct {
				SessionID string           `json:"sessionID"`
				Items     []map[string]any `json:"items"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode saveItems: %v", err)
			}
			fake.saveItems++
			fake.sessions[body.SessionID] = true
			for _, item := range body.Items {
				id, _ := item["id"].(string)
				title, _ := item["title"].(string)
				fake.titleByConn[id] = title
				fake.savedItems++
			}
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/connector/saveAttachment":
			var metadata struct {
				SessionID    string `json:"sessionID"`
				ParentItemID string `json:"parentItemID"`
				URL          string `json:"url"`
			}
			if err := json.Unmarshal([]byte(r.Header.Get("X-Metadata")), &metadata); err != nil {
				t.Errorf("decode attachment metadata: %v", err)
			}
			fake.sessions[metadata.SessionID] = true
			title := fake.titleByConn[metadata.ParentItemID]
			if fake.onAttach != nil {
				fake.onAttach(title)
			}
			if title == fake.failTitle {
				http.Error(w, "simulated attachment failure for "+title, http.StatusInternalServerError)
				return
			}
			fake.created = append(fake.created, fake.newSessionParent(title, metadata.URL))
			if fake.loseAttachmentResponse {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/api/users/0/items":
			w.Header().Set("Last-Modified-Version", "1")
			_ = json.NewEncoder(w).Encode([]any{})
		case r.URL.Path == "/api/users/0/items/top":
			added := time.Now().UTC().Format(time.RFC3339)
			top := []any{}
			for i := len(fake.created) - 1; i >= 0; i-- {
				p := fake.created[i]
				top = append(top, map[string]any{
					"key": p.key, "data": map[string]any{"title": p.title, "itemType": "journalArticle", "dateAdded": added},
					"library": map[string]any{"type": "user", "id": fake.libraryID},
				})
			}
			_ = json.NewEncoder(w).Encode(top)
		case strings.HasSuffix(r.URL.Path, "/children"):
			children := []any{}
			for _, p := range fake.created {
				if r.URL.Path == "/api/users/0/items/"+p.key+"/children" {
					children = append(children, map[string]any{
						"key": p.child, "library": map[string]any{"type": "user", "id": fake.libraryID},
						"data": map[string]any{
							"itemType": "attachment", "md5": md5ByTitle[p.title], "url": p.url,
							"parentItem": p.key, "linkMode": "imported_url", "dateAdded": time.Now().UTC().Format(time.RFC3339),
						},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(children)
		case strings.HasPrefix(r.URL.Path, "/api/users/0/items/"):
			fake.itemReads++
			key := strings.TrimPrefix(r.URL.Path, "/api/users/0/items/")
			for _, p := range fake.created {
				var data map[string]any
				switch key {
				case p.key:
					data = map[string]any{"itemType": "journalArticle", "title": p.title}
				case p.child:
					data = map[string]any{
						"itemType": "attachment", "parentItem": p.key, "md5": md5ByTitle[p.title], "linkMode": "imported_url",
					}
				default:
					continue
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"key": key, "library": map[string]any{"type": "user", "id": fake.libraryID}, "data": data,
				})
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return fake
}

func runImportApplySessionManifest(t *testing.T, failTitle string) (*importApplySessionFake, mutation.Envelope, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	titles := []string{"Paper A", "Paper B", "Paper C"}
	md5ByTitle := map[string]string{}
	var entries []importManifestEntry
	dir := ""
	for i, title := range titles {
		pdf := writeUploadFixture(t, fmt.Sprintf("paper-%d.pdf", i), []byte("%PDF-1.4\n"+title+"\n%%EOF"))
		sum, err := fileMD5(pdf)
		if err != nil {
			t.Fatal(err)
		}
		md5ByTitle[title] = sum
		dir = filepath.Dir(pdf)
		entries = append(entries, importManifestEntry{
			Path: pdf, Action: "create", Status: "resolved", Title: title,
			Item: map[string]any{"itemType": "journalArticle", "title": title},
		})
	}
	fake := startImportApplySessionFake(t, failTitle, md5ByTitle)
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion, Dir: dir, Entries: entries,
	})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	return fake, env, err
}

// Two identical entries in one manifest (same title, bytes and source URL)
// each commit with their own keys: the parent the first entry bound is not a
// candidate for the second, so the second is no false conflict.
func TestImportApplyStoredConnectorIdenticalEntriesKeepTheirOwnKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	const sourceURL = "https://example.org/paper.pdf"
	var entries []importManifestEntry
	hash, dir := "", ""
	for i := range 2 {
		pdf := writeUploadFixture(t, fmt.Sprintf("copy-%d.pdf", i), []byte("%PDF-1.4\nsame paper\n%%EOF"))
		sum, err := fileMD5(pdf)
		if err != nil {
			t.Fatal(err)
		}
		hash, dir = sum, filepath.Dir(pdf)
		entries = append(entries, importManifestEntry{
			Path: pdf, Action: "create", Status: "resolved", Title: "Paper A",
			Item: map[string]any{"itemType": "journalArticle", "title": "Paper A", "url": sourceURL},
		})
	}
	startImportApplySessionFake(t, "", map[string]string{"Paper A": hash})
	manifestPath := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Dir: dir, Entries: entries})
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", manifestPath})
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 2 {
		t.Fatalf("result = %+v err = %v, want both identical entries applied", env.Result, err)
	}
	want := [][2]string{{"PARENTAA", "ATTACHAA"}, {"PARENTA3", "ATTACHA3"}}
	for i, item := range env.Result.Items {
		reason, _ := item.Reason.(map[string]any)
		if reason["parent_key"] != want[i][0] || reason["attachment_key"] != want[i][1] || reason["attachment_url"] != sourceURL {
			t.Fatalf("entry %d reason = %#v, want keys %v and the unmarked source URL", i, reason, want[i])
		}
	}
}

// Zotero opens a progress window per connector save session and nothing
// closes one; 78 one-item sessions left the desktop unresponsive. One apply
// must therefore create all of its connector-bound entries in one session.
func TestImportApplyStoredConnectorCreatesShareOneSession(t *testing.T) {
	fake, env, err := runImportApplySessionManifest(t, "")
	if err != nil {
		t.Fatalf("apply failed: %v env=%+v", err, env)
	}
	if len(fake.sessions) != 1 || fake.saveItems != 1 || fake.savedItems != 3 {
		t.Fatalf("sessions=%d saveItems=%d items=%d, want 1 session saving 3 items",
			len(fake.sessions), fake.saveItems, fake.savedItems)
	}
	if env.Result == nil || env.Result.Summary.Applied != 3 {
		t.Fatalf("env = %+v, want 3 applied entries", env)
	}
	for i, title := range []string{"Paper A", "Paper B", "Paper C"} {
		item := env.Result.Items[i]
		if item.Status != "applied" || item.Key != importApplySessionKeys[title][0] {
			t.Fatalf("item %d = %+v, want applied with key %s", i, item, importApplySessionKeys[title][0])
		}
	}
}

// Batch-mates share one SaveItems, so a failure on entry 2 must neither stop
// entry 3 (already committed) nor blur which entry failed.
func TestImportApplyStoredConnectorSessionReportsPerEntryOutcome(t *testing.T) {
	fake, env, err := runImportApplySessionManifest(t, "Paper B")
	if err == nil {
		t.Fatalf("apply with a failed entry succeeded: %+v", env)
	}
	if len(fake.sessions) != 1 || fake.saveItems != 1 {
		t.Fatalf("sessions=%d saveItems=%d, want one shared session", len(fake.sessions), fake.saveItems)
	}
	if env.Result == nil || len(env.Result.Items) != 3 {
		t.Fatalf("env = %+v, want three per-entry results", env)
	}
	first, second, third := env.Result.Items[0], env.Result.Items[1], env.Result.Items[2]
	if first.Status != "applied" || first.Key != "PARENTAA" || third.Status != "applied" || third.Key != "PARENTAC" {
		t.Fatalf("items = %+v / %+v, want entries 1 and 3 applied with keys", first, third)
	}
	// The parent was committed before its file failed, so the entry is a
	// committed conflict (never a clean failure that invites a re-create).
	reason, _ := second.Reason.(map[string]any)
	message, _ := reason["message"].(string)
	if second.Status != "conflict" || reason["committed"] != true || reason["title"] != "Paper B" ||
		!strings.Contains(message, "simulated attachment failure for Paper B") {
		t.Fatalf("entry 2 = %+v, want committed conflict carrying the error text", second)
	}
	journal, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(journal) != 1 || len(journal[0].Ops) != 3 {
		t.Fatalf("journal = %+v err=%v, want one entry with three ops", journal, listErr)
	}
	want := []struct{ status, key string }{{"applied", "PARENTAA"}, {"conflict", ""}, {"applied", "PARENTAC"}}
	for i, op := range journal[0].Ops {
		if op.Status != want[i].status || (want[i].key != "" && op.Key != want[i].key) {
			t.Fatalf("journal op %d = %+v, want %s %s", i, op, want[i].status, want[i].key)
		}
	}
}

// The URL a stored connector import saves is the user's source URL, its own
// fragment included, with nothing of zotio's added to it.
func TestConnectorAttachmentURLAddsNothingToTheSource(t *testing.T) {
	const source = "https://doi.org/10.1234/example#page=2"
	got, err := connectorAttachmentURL("  " + source + " ")
	if err != nil {
		t.Fatal(err)
	}
	if got != source || !attachmentURLMatches(source, got) || attachmentURLMatches(source+"&zotio-write-0123", got) {
		t.Fatalf("saved URL = %q, want exactly %q and an exact-URL match", got, source)
	}
	if _, err := connectorAttachmentURL("not-a-url"); err == nil {
		t.Fatal("relative source URL accepted for a connector attachment")
	}
}

func TestImportApplyUploadModeIsInvalid(t *testing.T) {
	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	_, _, err := runImportApplyTestCmd(t, []string{"--attach-mode", "upload", manifestPath})
	if err == nil || !strings.Contains(err.Error(), "--attach-mode must be one of none, linked-file, stored") {
		t.Fatalf("err = %v, want upload invalid error", err)
	}
}

func TestImportApplyFileModesRejectFetchPDF(t *testing.T) {
	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	for _, mode := range []string{"stored", "linked-file"} {
		_, _, err := runImportApplyTestCmd(t, []string{"--attach-mode", mode, "--fetch-pdf", manifestPath})
		if err == nil || !strings.Contains(err.Error(), "--fetch-pdf cannot be combined with --attach-mode "+mode) {
			t.Fatalf("%s: err = %v, want redundant PDF sources rejected before writes", mode, err)
		}
	}
}

// TestImportApplyFetchPDFPlansCreateAndResolverSeparately previews the two ops
// --fetch-pdf must plan. The connector ping is stubbed and the base URL pinned
// like every other connector preview in this file: the default rootFlags route
// resolves via "auto", which probes the real desktop on port 23119, so the test
// otherwise passed only on a machine running Zotero and failed everywhere else.
func TestImportApplyFetchPDFPlansCreateAndResolverSeparately(t *testing.T) {
	oldPing := connectorPing
	defer func() { connectorPing = oldPing }()
	connectorPing = func(ctx context.Context, c *connector.Client) error { return nil }

	manifestPath := writeImportApplyTestManifest(t, importApplyTestManifest())
	flags := &rootFlags{asJSON: true, via: "connector", configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), maxChanges: -1}
	env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--fetch-pdf", manifestPath})
	if err != nil {
		t.Fatalf("import apply --fetch-pdf preview: %v; stderr=%s", err, stderr)
	}
	if len(env.Plan.Operations) < 2 {
		t.Fatalf("plan = %+v, want separate parent and resolver operations", env.Plan)
	}
	if env.Plan.Operations[0].ID != "import.apply:001:create" ||
		env.Plan.Operations[1].ID != "import.apply:001:resolver-pdf" ||
		env.Plan.Operations[1].Kind != "attachment_create" {
		t.Fatalf("first operations = %+v, want parent create then conditional resolver attachment", env.Plan.Operations[:2])
	}
}

func TestImportApplyStoredConnectorRejectsBadSourceBeforeSave(t *testing.T) {
	for _, tc := range []struct {
		via string
		yes bool
	}{{"connector", false}, {"connector", true}, {"auto", true}} {
		t.Run(fmt.Sprintf("%s/apply=%t", tc.via, tc.yes), func(t *testing.T) {
			m := importApplyCollectionManifest("")
			m.Collection = ""
			m.Entries[1].Item = map[string]any{"itemType": "journalArticle", "title": "Paper B", "url": "relative.pdf"}
			m.Entries[1].IdentifierType = ""
			flags := importApplyConnectorTestFlags(t)
			flags.via, flags.yes = tc.via, tc.yes
			fake, _, err := runImportApplyConnectorRun(t, context.Background(), m, flags, nil, "--attach-mode", "stored")
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), "manifest entry 2: connector attachment URL") || fake.saveItems != 0 {
				t.Fatalf("saveItems=%d err=%v, want a source error before any create", fake.saveItems, err)
			}
		})
	}
}

func TestImportApplyStoredRejectsMissingTitleBeforeRoute(t *testing.T) {
	manifest := importApplyTestManifest()
	manifest.Entries[0].Item["title"] = ""
	manifestPath := writeImportApplyTestManifest(t, manifest)
	_, _, err := runImportApplyTestCmd(t, []string{"--attach-mode", "stored", manifestPath})
	if err == nil || !strings.Contains(err.Error(), "stored create missing title") {
		t.Fatalf("err = %v, want missing title rejected before connector routing", err)
	}
}

func TestStoredConnectorCreateResultPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	status, detail, err := storedConnectorCreateResult(
		ctx,
		&rootFlags{},
		&importApplyStoredEntry{
			item:  map[string]any{"itemType": "journalArticle", "title": "Cancelled Paper"},
			title: "Cancelled Paper", priorParents: map[string]bool{},
		},
		itemCreateResult{Via: "connector", Session: "session-1", ConnKey: "connector-1", CreatedAfter: time.Now()},
		"file:///papers/cancelled.pdf",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	)
	if status != "conflict" || !errors.Is(err, context.Canceled) {
		t.Fatalf("status=%q err=%v, want committed conflict with context cancellation", status, err)
	}
	if detail["committed"] != true || detail["title"] != "Cancelled Paper" ||
		detail["session"] != "session-1" || detail["connector_key"] != "connector-1" {
		t.Fatalf("detail = %#v, want recoverable committed-write evidence", detail)
	}
}

func TestOrphanedConnectorParentDetailOmitsUnprovenKey(t *testing.T) {
	detail := orphanedConnectorParentDetail(itemCreateResult{
		Via: "connector", WebKey: "UNPROVEN", Session: "session-1", ConnKey: "connector-1",
	}, "New Paper", errors.New("target filing failed"))
	if _, ok := detail["parent_key"]; ok {
		t.Fatalf("detail = %#v, must not claim a title-only match as the created parent", detail)
	}
	if detail["committed"] != true || detail["session"] != "session-1" || detail["connector_key"] != "connector-1" {
		t.Fatalf("detail = %#v, want committed connector evidence without a guessed key", detail)
	}
}

func TestCreatedItemKey(t *testing.T) {
	for _, receipt := range []string{
		`{"success":{"0":"KEY1"},"successful":{"0":{"key":"KEY2"}}}`,
		`{"success":{"0":"KEY1","1":"KEY2"}}`,
		`{"success":{"0":"KEY1"},"failed":{"0":{"code":400}}}`,
	} {
		if key, ok := createdItemKey(json.RawMessage(receipt)); ok || key != "" {
			t.Fatalf("contradictory receipt %s returned key %q", receipt, key)
		}
	}
	if key, ok := createdItemKey(json.RawMessage(`{"success":{"0":"KEY1"}}`)); !ok || key != "KEY1" {
		t.Fatalf("success key = %q, %v; want KEY1, true", key, ok)
	}
	if key, ok := createdItemKey(json.RawMessage(`{"successful":{"0":{"key":"KEY2"}}}`)); !ok || key != "KEY2" {
		t.Fatalf("successful key = %q, %v; want KEY2, true", key, ok)
	}
	if key, ok := createdItemKey(json.RawMessage(`{"failed":{"0":{"code":400}}}`)); ok || key != "" {
		t.Fatalf("failed key = %q, %v; want empty, false", key, ok)
	}
}

func importApplyTestManifest() importManifest {
	return importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Dir:           filepath.Join(string(filepath.Separator), "tmp"),
		Entries: []importManifestEntry{
			{
				Path:   filepath.Join(string(filepath.Separator), "tmp", "create.pdf"),
				Action: "create",
				Status: "resolved",
				Title:  "Created Paper",
				Item: map[string]any{
					"itemType": "journalArticle",
					"title":    "Created Paper",
				},
			},
			{
				Path:       filepath.Join(string(filepath.Separator), "tmp", "attach.pdf"),
				Action:     "attach",
				Status:     "resolved",
				MatchedKey: "MATCH1",
				Title:      "Attach Paper",
			},
			{
				Path:           filepath.Join(string(filepath.Separator), "tmp", "duplicate.pdf"),
				Classification: "duplicate",
				Action:         "skip",
				Status:         "resolved",
				MatchedKey:     "DUP1",
				Title:          "Duplicate Paper",
			},
		},
	}
}

func writeImportApplyTestManifest(t *testing.T, m importManifest) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create manifest: %v", err)
	}
	if err := writeImportManifest(f, m); err != nil {
		_ = f.Close()
		t.Fatalf("write manifest: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close manifest: %v", err)
	}
	return path
}

func runImportApplyTestCmd(t *testing.T, args []string) (mutation.Envelope, string, error) {
	t.Helper()
	return runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1}, args)
}

func runImportApplyTestCmdWithFlags(t *testing.T, flags *rootFlags, args []string) (mutation.Envelope, string, error) {
	t.Helper()
	return runImportApplyTestCmdContext(t, context.Background(), flags, args)
}

func runImportApplyTestCmdContext(t *testing.T, ctx context.Context, flags *rootFlags, args []string) (mutation.Envelope, string, error) {
	t.Helper()
	cmd := newImportApplyCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	var env mutation.Envelope
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
			t.Fatalf("decode mutation envelope %q: %v", out.String(), decodeErr)
		}
	}
	return env, errOut.String(), err
}

func stubConfirmStoredKeysServer(t *testing.T, top []any, children map[string][]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/users/0/items/top", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(top)
	})
	mux.HandleFunc("/users/0/items/", func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/users/0/items/"), "/children")
		rows := children[key]
		if rows == nil {
			rows = []any{}
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func confirmStoredKeysTestFlags(t *testing.T, srv *httptest.Server) *rootFlags {
	t.Helper()
	return &rootFlags{
		asJSON:     true,
		timeout:    5 * time.Second,
		configPath: testConfigFile(t, srv.URL+"/users/0"),
	}
}

// TestConfirmStoredConnectorKeysBindsMD5AndSourceURL pins the success arm's
// predicate precision: only a child matching BOTH the file MD5 and this
// write's exact source URL binds the committed write to its keys. A
// same-filename sibling with different content, the source URL on the wrong
// bytes, and the right bytes under another URL must not count — Zotero renames
// stored files after the parent title, so neither filename nor title can
// identify this write.
func TestConfirmStoredConnectorKeysBindsMD5AndSourceURL(t *testing.T) {
	const wantMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	const sourceURL = "https://example.org/paper.pdf"
	added := time.Now().UTC().Format(time.RFC3339)
	srv := stubConfirmStoredKeysServer(t,
		[]any{
			map[string]any{"key": "PARENTX2", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added},
			map[string]any{"key": "STALEXX2", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": "2020-01-01T00:00:00Z"},
		},
		map[string][]any{
			"PARENTX2": {
				map[string]any{"key": "DECOYXX2", "data": map[string]any{
					"itemType": "attachment", "filename": "paper.pdf",
					"md5": "feedfacefeedfacefeedfacefeedface",
					"url": "https://example.org/other.pdf",
				}},
				map[string]any{"key": "DECOYXX3", "data": map[string]any{
					"itemType": "attachment", "filename": "paper.pdf",
					"md5": "feedfacefeedfacefeedfacefeedface",
					"url": sourceURL,
				}},
				map[string]any{"key": "DECOYXX4", "data": map[string]any{
					"itemType": "attachment", "filename": "paper.pdf",
					"md5": wantMD5,
					"url": sourceURL + "#page=2",
				}},
				map[string]any{"key": "DECOYXX5", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": sourceURL, "deleted": 1,
				}},
				map[string]any{"key": "DECOYXX6", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": sourceURL, "parentItem": "OTHERXX2",
				}},
				map[string]any{"key": "DECOYXX7", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": sourceURL, "linkMode": "linked_file",
				}},
				map[string]any{"key": "DECOYXX8", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5, "url": sourceURL, "linkMode": "linked_url",
				}},
				// Right bytes and URL, but not a Zotero key (0, 1 and lower
				// case are outside Zotero's alphabet): never recorded.
				map[string]any{"key": "attach01", "data": map[string]any{
					"itemType": "attachment", "filename": "paper.pdf",
					"md5": wantMD5,
					"url": sourceURL,
				}},
				map[string]any{"key": "ATTACHX2", "data": map[string]any{
					"itemType": "attachment", "filename": "paper.pdf",
					"md5": strings.ToUpper(wantMD5),
					"url": sourceURL,
				}},
			},
		},
	)
	flags := confirmStoredKeysTestFlags(t, srv)
	item := map[string]any{"title": "Marked Paper", "itemType": "journalArticle"}

	receipt, parentMatches, fileMatches, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, time.Now().Add(-time.Minute), map[string]bool{}, sourceURL, wantMD5)
	if err != nil {
		t.Fatalf("confirmStoredConnectorKeys: %v", err)
	}
	if receipt.ParentKey != "PARENTX2" || receipt.AttachmentKey != "ATTACHX2" || receipt.FileMD5 != wantMD5 {
		t.Fatalf("receipt = %+v, want PARENTX2/ATTACHX2 with the original PDF digest", receipt)
	}
	if parentMatches != 1 || fileMatches != 1 {
		t.Fatalf("matches = %d/%d, want 1/1: the stale title match and all decoys must not count", parentMatches, fileMatches)
	}
}

// TestConfirmStoredConnectorKeysRefusesAmbiguousMatch pins the ambiguity arm
// with counts: two recent parents holding the same bytes from the same source
// URL (a concurrent identical import) is a committed conflict, never a guess.
func TestConfirmStoredConnectorKeysRefusesAmbiguousMatch(t *testing.T) {
	const wantMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	const sourceURL = "https://example.org/paper.pdf"
	added := time.Now().UTC().Format(time.RFC3339)
	child := func(key string) any {
		return map[string]any{"key": key, "data": map[string]any{
			"itemType": "attachment", "md5": wantMD5,
			"url": sourceURL,
		}}
	}
	srv := stubConfirmStoredKeysServer(t,
		[]any{
			map[string]any{"key": "PARENTX2", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added},
			map[string]any{"key": "PARENTX3", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added},
		},
		map[string][]any{"PARENTX2": {child("ATTACHX2")}, "PARENTX3": {child("ATTACHX3")}},
	)
	flags := confirmStoredKeysTestFlags(t, srv)
	item := map[string]any{"title": "Marked Paper", "itemType": "journalArticle"}

	_, parentMatches, fileMatches, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, time.Now().Add(-time.Minute), map[string]bool{}, sourceURL, wantMD5)
	if err == nil || !strings.Contains(err.Error(), "refusing to guess") {
		t.Fatalf("err = %v, want the refusing-to-guess conflict", err)
	}
	if parentMatches != 2 || fileMatches != 2 {
		t.Fatalf("matches = %d/%d, want 2/2", parentMatches, fileMatches)
	}
}

// TestConfirmStoredConnectorKeysTimesOut pins the timeout arm: a parent that
// never gains the bytes from the source URL reports counts and a deadline
// error, not a key and not a hang.
func TestConfirmStoredConnectorKeysTimesOut(t *testing.T) {
	oldTimeout := storedConnectorRecoveryTimeout
	oldInterval := connectorReparentPollInterval
	storedConnectorRecoveryTimeout = 0
	connectorReparentPollInterval = time.Millisecond
	t.Cleanup(func() {
		storedConnectorRecoveryTimeout = oldTimeout
		connectorReparentPollInterval = oldInterval
	})
	const wantMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	const sourceURL = "https://example.org/paper.pdf"
	added := time.Now().UTC().Format(time.RFC3339)
	srv := stubConfirmStoredKeysServer(t,
		[]any{
			map[string]any{"key": "PARENTX2", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added},
		},
		map[string][]any{
			"PARENTX2": {
				map[string]any{"key": "DECOYXX2", "data": map[string]any{
					"itemType": "attachment", "md5": wantMD5,
					"url": "https://example.org/unmarked.pdf",
				}},
			},
		},
	)
	flags := confirmStoredKeysTestFlags(t, srv)
	item := map[string]any{"title": "Marked Paper", "itemType": "journalArticle"}

	_, parentMatches, fileMatches, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, time.Now().Add(-time.Minute), map[string]bool{}, sourceURL, wantMD5)
	if err == nil || !strings.Contains(err.Error(), "did not appear") {
		t.Fatalf("err = %v, want the source-URL PDF timeout", err)
	}
	if parentMatches != 1 || fileMatches != 0 {
		t.Fatalf("matches = %d/%d, want 1/0", parentMatches, fileMatches)
	}
}

// An earlier identical import (same title, type, bytes and source URL) that
// already sat inside the window before this save is never this write's
// parent: with this write's own attachment not yet visible, recovery records
// no keys and reports a conflict.
func TestConfirmStoredConnectorKeysIgnoresEarlierIdenticalImport(t *testing.T) {
	oldTimeout := storedConnectorRecoveryTimeout
	oldInterval := connectorReparentPollInterval
	storedConnectorRecoveryTimeout = 0
	connectorReparentPollInterval = time.Millisecond
	t.Cleanup(func() {
		storedConnectorRecoveryTimeout = oldTimeout
		connectorReparentPollInterval = oldInterval
	})
	const wantMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	const sourceURL = "https://example.org/paper.pdf"
	added := time.Now().UTC().Format(time.RFC3339)
	srv := stubConfirmStoredKeysServer(t,
		[]any{map[string]any{"key": "EARLIERX", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added}},
		map[string][]any{"EARLIERX": {map[string]any{"key": "EARLYPDF", "data": map[string]any{
			"itemType": "attachment", "md5": wantMD5, "url": sourceURL,
		}}}},
	)
	flags := confirmStoredKeysTestFlags(t, srv)
	item := map[string]any{"title": "Marked Paper", "itemType": "journalArticle"}
	floor := time.Now().Add(-time.Minute)
	prior, err := snapshotRecentParents(context.Background(), flags, floor)
	if err != nil || !prior["EARLIERX"] {
		t.Fatalf("snapshot = %v, %v; want the earlier import recorded", prior, err)
	}

	receipt, parentMatches, fileMatches, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, floor, prior, sourceURL, wantMD5)
	if err == nil || receipt != (storedImportReceipt{}) {
		t.Fatalf("receipt = %+v err = %v, want no keys and a conflict", receipt, err)
	}
	if parentMatches != 0 || fileMatches != 0 {
		t.Fatalf("matches = %d/%d, want 0/0: the earlier import is not a candidate", parentMatches, fileMatches)
	}
	// Without a before-save snapshot nothing tells the earlier import from
	// this write, so recovery records no keys at all.
	if receipt, _, _, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, floor, nil, sourceURL, wantMD5); err == nil || receipt != (storedImportReceipt{}) {
		t.Fatalf("without a snapshot: receipt = %+v err = %v, want no keys and a conflict", receipt, err)
	}
}

func TestRecentTopItemsSinceRefusesRepeatedKeys(t *testing.T) {
	floor := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := r.URL.Query().Get("start")
		if start != "0" && start != strconv.Itoa(recentItemLookupLimit) {
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		page := make([]map[string]string, recentItemLookupLimit)
		for i := range page {
			page[i] = map[string]string{"key": fmt.Sprintf("NEW%05d", i), "dateAdded": floor.Format(time.RFC3339), "title": start}
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL + "/users/0"}, 5*time.Second, 0)
	if items, err := recentTopItemsSince(c, floor); err == nil || !strings.Contains(err.Error(), "no new keys") || items != nil {
		t.Fatalf("got %d items, err = %v; want refusal on repeated keys", len(items), err)
	}
}

// The window read pages past the newest page: an item still inside the window
// on a later page is part of the snapshot, and paging stops at the first item
// older than the floor.
func TestRecentTopItemsSincePagesTheWholeWindow(t *testing.T) {
	floor := time.Now().Add(-time.Minute)
	inside := time.Now().UTC().Format(time.RFC3339)
	var starts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := r.URL.Query().Get("start")
		starts = append(starts, start)
		page := []any{}
		switch start {
		case "0":
			for i := range recentItemLookupLimit {
				page = append(page, map[string]any{"key": fmt.Sprintf("NEW%05d", i), "dateAdded": inside})
			}
		case strconv.Itoa(recentItemLookupLimit):
			page = append(page,
				map[string]any{"key": "LASTINWN", "dateAdded": inside},
				map[string]any{"key": "OUTSIDE1", "dateAdded": "2020-01-01T00:00:00Z"},
			)
		default:
			t.Errorf("read past the window at start=%s", start)
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL + "/users/0"}, 5*time.Second, 0)
	items, err := recentTopItemsSince(c, floor)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != recentItemLookupLimit+1 || items[len(items)-1].key != "LASTINWN" || len(starts) != 2 {
		t.Fatalf("items = %d (last %+v), reads at %v; want the whole window across two pages", len(items), items[len(items)-1], starts)
	}
}

// A save whose attachment could not be told from an earlier identical import
// afterwards is worse than a refused save: when the before-save read fails,
// the entry fails with that error and nothing reaches Zotero.
func TestImportApplyStoredConnectorRefusesSaveWithoutSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	var saves []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/connector/getSelectedCollection" {
			_, _ = w.Write([]byte(`{"libraryID":1,"targets":[{"id":"L1","name":"My Library","level":0}]}`))
			return
		}
		mu.Lock()
		saves = append(saves, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)
	oldConnector, oldPing, oldSnapshot := connectorForCreate, connectorPing, snapshotRecentParents
	connectorForCreate = func(*rootFlags) (*connector.Client, error) {
		return connector.New(server.URL+"/connector", time.Second), nil
	}
	connectorPing = func(context.Context, *connector.Client) error { return nil }
	snapshotRecentParents = func(context.Context, *rootFlags, time.Time) (map[string]bool, error) {
		return nil, errors.New("desktop read unavailable")
	}
	t.Cleanup(func() { connectorForCreate, connectorPing, snapshotRecentParents = oldConnector, oldPing, oldSnapshot })
	flags := &rootFlags{asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Path: path, Action: "create", Status: "resolved", Title: "Paper A", Item: map[string]any{"itemType": "journalArticle", "title": "Paper A"},
	}}}
	cmd := newImportApplyCmd(flags)
	cmd.SetContext(context.Background())
	status, detail, err := importApplyOps(cmd, flags, nil, nil, manifest, "stored", false, "")[0].Apply()
	if status != "failed" || detail != nil || err == nil || !strings.Contains(err.Error(), "desktop read unavailable") {
		t.Fatalf("status=%s detail=%v err=%v, want a clean failure naming the read error", status, detail, err)
	}
	journal, err := journalDir()
	if err != nil {
		t.Fatal(err)
	}
	intents, _ := filepath.Glob(filepath.Join(journal+".import-pending", "*.json"))
	mu.Lock()
	defer mu.Unlock()
	if len(saves) != 0 || len(intents) != 0 {
		t.Fatalf("connector writes=%v intents=%v, want nothing written", saves, intents)
	}
}

// TestConfirmStoredConnectorKeysReportsChildReadError pins the arm where a
// matching parent's children cannot be read: after the deadline the child read
// error comes back, so the committed write is not mislabelled as "the PDF never
// appeared" and is never keyed from an unread parent.
func TestConfirmStoredConnectorKeysReportsChildReadError(t *testing.T) {
	fastRetryBackoff(t)
	oldTimeout := storedConnectorRecoveryTimeout
	oldInterval := connectorReparentPollInterval
	storedConnectorRecoveryTimeout = 0
	connectorReparentPollInterval = time.Millisecond
	t.Cleanup(func() {
		storedConnectorRecoveryTimeout = oldTimeout
		connectorReparentPollInterval = oldInterval
	})
	added := time.Now().UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/users/0/items/top", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]any{
			map[string]any{"key": "PARENTX2", "title": "Marked Paper", "itemType": "journalArticle", "dateAdded": added},
		})
	})
	mux.HandleFunc("/users/0/items/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"children unavailable"}`, http.StatusBadRequest)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	flags := confirmStoredKeysTestFlags(t, srv)
	item := map[string]any{"title": "Marked Paper", "itemType": "journalArticle"}

	receipt, parentMatches, fileMatches, err := confirmStoredConnectorKeys(
		context.Background(), flags, item, time.Now().Add(-time.Minute), map[string]bool{}, "https://example.org/paper.pdf", "d41d8cd98f00b204e9800998ecf8427e")
	if err == nil || !strings.Contains(err.Error(), "listing children of PARENTX2") {
		t.Fatalf("err = %v, want the child read error", err)
	}
	if receipt != (storedImportReceipt{}) || parentMatches != 1 || fileMatches != 0 {
		t.Fatalf("receipt=%+v matches=%d/%d, want no keys and 1/0 matches", receipt, parentMatches, fileMatches)
	}
}

// seedImportApplyCollections points the default store at a fresh HOME and
// records keys as synced collections, so destination verification can pass.
func seedImportApplyCollections(t *testing.T, keys ...string) {
	t.Helper()
	restore := SnapshotGlobals()
	t.Cleanup(restore)
	setActiveGroupID("")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatalf("defaultDBPath: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, key := range keys {
		if err := db.Upsert("collections", key, json.RawMessage(`{"key":"`+key+`","data":{"name":"`+key+`"}}`)); err != nil {
			_ = db.Close()
			t.Fatalf("seed collection %s: %v", key, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// importApplyCollectionWebFake is a Web API that records each created item's
// collections and counts POSTs.
type importApplyCollectionWebFake struct {
	mu          sync.Mutex
	posts       int
	collections [][]string
}

func startImportApplyCollectionWebFake(t *testing.T) (*importApplyCollectionWebFake, *httptest.Server) {
	t.Helper()
	fake := &importApplyCollectionWebFake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case r.Method == http.MethodGet && path == "/items/new":
			_, _ = fmt.Fprint(w, `{"itemType":"journalArticle","title":"","creators":[]}`)
		case r.Method == http.MethodPost && path == "/items":
			var items []map[string]any
			if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			fake.posts++
			var got []string
			if raw, ok := items[0]["collections"].([]any); ok {
				for _, c := range raw {
					s, _ := c.(string)
					got = append(got, s)
				}
			}
			fake.collections = append(fake.collections, got)
			_, _ = fmt.Fprintf(w, `{"success":{"0":"NEWKEY%02d"}}`, fake.posts)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return fake, srv
}

// importApplyCollectionManifest has three creates under default C1; the
// third entry overrides to override (empty = no override).
func importApplyCollectionManifest(override string) importManifest {
	entries := make([]importManifestEntry, 0, 3)
	for _, title := range []string{"Paper A", "Paper B", "Paper C"} {
		entries = append(entries, importManifestEntry{
			Action: "create", Status: "resolved", Title: title,
			Item: map[string]any{"itemType": "journalArticle", "title": title},
		})
	}
	entries[2].Collection = override
	return importManifest{SchemaVersion: importManifestSchemaVersion, Collection: "C1", Entries: entries}
}

func TestImportApplyWebCreatesFileIntoDestinationCollection(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want [][]string
	}{
		{"manifest default with entry override", nil, [][]string{{"C1"}, {"C1"}, {"C2"}}},
		{"run flag overrides default but not entry", []string{"--to", "ABCD2345"}, [][]string{{"ABCD2345"}, {"ABCD2345"}, {"C2"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedImportApplyCollections(t, "C1", "C2", "ABCD2345")
			fake, srv := startImportApplyCollectionWebFake(t)
			manifestPath := writeImportApplyTestManifest(t, importApplyCollectionManifest("C2"))
			flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, srv.URL+"/users/0")}
			env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, append(tc.args, manifestPath))
			if err != nil {
				t.Fatalf("apply: %v; env=%+v stderr=%s", err, env, stderr)
			}
			if fmt.Sprint(fake.collections) != fmt.Sprint(tc.want) {
				t.Fatalf("created collections = %v, want %v", fake.collections, tc.want)
			}
		})
	}
}

func TestImportApplyPreviewShowsDestinationPerCreate(t *testing.T) {
	seedImportApplyCollections(t, "C1", "C2")
	m := importApplyCollectionManifest("C2")
	m.Entries = append(m.Entries, importManifestEntry{Action: "attach", Status: "resolved", MatchedKey: "MATCH1", Path: "/tmp/a.pdf"})
	env, _, err := runImportApplyTestCmd(t, []string{writeImportApplyTestManifest(t, m)})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	want := []string{"C1", "C1", "C2", ""}
	if len(env.Plan.Operations) != len(want) {
		t.Fatalf("operations = %+v, want %d", env.Plan.Operations, len(want))
	}
	for i, item := range env.Plan.Operations {
		got := ""
		for _, change := range item.Changes {
			if change.Field == "collection" {
				got, _ = change.Add.(string)
			}
		}
		if got != want[i] {
			t.Fatalf("op %d destination = %q, want %q (attach entries are not re-filed); ops=%+v", i, got, want[i], env.Plan.Operations)
		}
	}
}

func TestImportApplyManifestWithoutCollectionCreatesUnfiled(t *testing.T) {
	seedImportApplyCollections(t)
	fake, srv := startImportApplyCollectionWebFake(t)
	m := importApplyCollectionManifest("")
	m.Collection = ""
	manifestPath := writeImportApplyTestManifest(t, m)
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, srv.URL+"/users/0")}
	if _, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{manifestPath}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if fake.posts != 3 || fmt.Sprint(fake.collections) != "[[] [] []]" {
		t.Fatalf("posts=%d collections=%v, want three unfiled creates", fake.posts, fake.collections)
	}
}

// A Web import run journals each created item under its real Zotero key, so
// `journal undo` plans one trash per created item instead of refusing the run.
func TestImportApplyWebCreatesAreUndoable(t *testing.T) {
	seedImportApplyCollections(t)
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	_, srv := startImportApplyCollectionWebFake(t)
	m := importApplyCollectionManifest("")
	m.Collection = ""
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, srv.URL+"/users/0")}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{writeImportApplyTestManifest(t, m)})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	journal, _ := env.Journal.(map[string]any)
	runID, _ := journal["run_id"].(string)
	entry, _, err := readJournalEntryForUndo(runID)
	if err != nil {
		t.Fatalf("read journal %q: %v", runID, err)
	}
	inverse, refused := mutation.InverseOps(entry)
	if len(refused) != 0 {
		t.Fatalf("refused = %+v, want none", refused)
	}
	var keys []string
	for _, inv := range inverse {
		if inv.Kind != "undo.item_create" {
			t.Fatalf("inverse kind = %q, want undo.item_create", inv.Kind)
		}
		keys = append(keys, inv.Key)
	}
	if fmt.Sprint(keys) != "[NEWKEY01 NEWKEY02 NEWKEY03]" {
		t.Fatalf("undo keys = %v, want the three created keys", keys)
	}
}

func runImportApplyConnectorCollectionManifest(t *testing.T, override string) (*importApplySessionFake, mutation.Envelope, error) {
	t.Helper()
	seedImportApplyCollections(t, "C1", "C2", "ABCD2345")
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	m := importApplyCollectionManifest(override)
	md5ByTitle := map[string]string{}
	for i := range m.Entries {
		title := m.Entries[i].Title
		pdf := writeUploadFixture(t, fmt.Sprintf("paper-%d.pdf", i), []byte("%PDF-1.4\n"+title+"\n%%EOF"))
		sum, err := fileMD5(pdf)
		if err != nil {
			t.Fatal(err)
		}
		md5ByTitle[title] = sum
		m.Entries[i].Path = pdf
		m.Dir = filepath.Dir(pdf)
	}
	fake := startImportApplySessionFake(t, "", md5ByTitle)
	flags := &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", writeImportApplyTestManifest(t, m)})
	return fake, env, err
}

func TestImportApplyConnectorRefusesEntryWithOtherDestination(t *testing.T) {
	fake, _, err := runImportApplyConnectorCollectionManifest(t, "C2")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("err = %v, want usage refusal", err)
	}
	for _, want := range []string{"entry 3", "Paper C", "C2", "C1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name %q", err, want)
		}
	}
	if fake.saveItems != 0 || len(fake.sessions) != 0 {
		t.Fatalf("saveItems=%d sessions=%d, want no session before the refusal", fake.saveItems, len(fake.sessions))
	}
}

func TestImportApplyConnectorSessionTargetsDestination(t *testing.T) {
	fake, env, err := runImportApplyConnectorCollectionManifest(t, "")
	if err != nil {
		t.Fatalf("apply: %v env=%+v", err, env)
	}
	if len(fake.sessions) != 1 || fake.saveItems != 1 || fake.savedItems != 3 {
		t.Fatalf("sessions=%d saveItems=%d items=%d, want one session saving 3 items", len(fake.sessions), fake.saveItems, fake.savedItems)
	}
	if fmt.Sprint(fake.targets) != "[C7]" {
		t.Fatalf("updateSession targets = %v, want [C7] resolved from C1", fake.targets)
	}
}

func importApplyConnectorTestFlags(t *testing.T) *rootFlags {
	t.Helper()
	return &rootFlags{
		asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0"),
	}
}

// runImportApplyConnectorRun gives every entry of m its own PDF, starts the
// session fake with collections C1 and C2 synced, lets prepare adjust the fake
// (paths maps each entry title to its PDF), and applies m through the
// connector under ctx. A nil flags uses importApplyConnectorTestFlags.
func runImportApplyConnectorRun(t *testing.T, ctx context.Context, m importManifest, flags *rootFlags, prepare func(fake *importApplySessionFake, paths map[string]string), args ...string) (*importApplySessionFake, mutation.Envelope, error) {
	t.Helper()
	seedImportApplyCollections(t, "C1", "C2", "ABCD2345")
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	md5ByTitle := map[string]string{}
	paths := map[string]string{}
	for i := range m.Entries {
		title := m.Entries[i].Title
		pdf := writeUploadFixture(t, fmt.Sprintf("paper-%d.pdf", i), []byte("%PDF-1.4\n"+title+"\n%%EOF"))
		sum, err := fileMD5(pdf)
		if err != nil {
			t.Fatal(err)
		}
		md5ByTitle[title] = sum
		paths[title] = pdf
		m.Entries[i].Path = pdf
		m.Dir = filepath.Dir(pdf)
	}
	fake := startImportApplySessionFake(t, "", md5ByTitle)
	if prepare != nil {
		prepare(fake, paths)
	}
	if flags == nil {
		flags = importApplyConnectorTestFlags(t)
	}
	env, _, err := runImportApplyTestCmdContext(t, ctx, flags, append(args, writeImportApplyTestManifest(t, m)))
	return fake, env, err
}

// A connector session files into one target. An item that already lists
// another collection would otherwise leave the shared session and be filed
// into that collection while the preview and journal name the destination.
func TestImportApplyConnectorRefusesItemListingOtherCollection(t *testing.T) {
	m := importApplyCollectionManifest("")
	m.Entries[1].Item["collections"] = []any{"C2"}
	fake, _, err := runImportApplyConnectorRun(t, context.Background(), m, nil, nil, "--attach-mode", "stored")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("err = %v (exit %d), want usage refusal", err, ExitCode(err))
	}
	for _, want := range []string{"entry 2", "Paper B", "C2", "C1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name %q", err, want)
		}
	}
	if fake.saveItems != 0 || len(fake.sessions) != 0 {
		t.Fatalf("saveItems=%d sessions=%d, want no connector save before the refusal", fake.saveItems, len(fake.sessions))
	}
}

func importApplyRecognizeManifest() importManifest {
	return importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Classification: "unidentified", Action: "recognize", Status: "unresolved", Title: "Scan",
	}}}
}

// A recognize entry creates an item too, so the run's destination must file
// it: through the recognition's own save session, after recognition settles,
// so Zotero moves the recognized parent rather than the PDF.
func TestImportApplyRecognizeFilesIntoDestination(t *testing.T) {
	fake, env, err := runImportApplyConnectorRun(t, context.Background(), importApplyRecognizeManifest(), nil, nil, "--to", "ABCD2345")
	if err != nil {
		t.Fatalf("apply: %v env=%+v", err, env)
	}
	if len(fake.standalone) != 1 || fmt.Sprint(fake.targets) != "[C7]" {
		t.Fatalf("standalone sessions=%v targets=%v, want one recognition session filed into C7 (ABCD2345)", fake.standalone, fake.targets)
	}
	session := fake.standalone[0]
	if want := []string{"getRecognizedItem " + session, "updateSession " + session}; fmt.Sprint(fake.calls) != fmt.Sprint(want) {
		t.Fatalf("connector calls = %v, want %v", fake.calls, want)
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "applied" || reason["collection_key"] != "ABCD2345" {
		t.Fatalf("result = %+v, want applied and filed into ABCD2345", item)
	}
}

func TestImportApplyUnknownDestinationLiveCheck(t *testing.T) {
	t.Run("live 404 is not found", func(t *testing.T) {
		seedImportApplyCollections(t, "C1")
		fake, srv := startImportApplyCollectionWebFake(t)
		manifestPath := writeImportApplyTestManifest(t, importApplyCollectionManifest(""))
		flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, srv.URL+"/users/0")}
		_, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--to", "ZZZZ2222", manifestPath})
		if err == nil || ExitCode(err) != 3 || !strings.Contains(err.Error(), "ZZZZ2222") {
			t.Fatalf("err = %v (exit %d), want not-found refusal naming ZZZZ2222", err, ExitCode(err))
		}
		if fake.posts != 0 {
			t.Fatalf("posts = %d, want none before the refusal", fake.posts)
		}
	})
	t.Run("unreachable live check is a precondition", func(t *testing.T) {
		seedImportApplyCollections(t, "C1")
		manifestPath := writeImportApplyTestManifest(t, importApplyCollectionManifest(""))
		flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, timeout: time.Second, configPath: testConfigFile(t, "http://127.0.0.1:1/users/0")}
		_, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--to", "ZZZZ2222", manifestPath})
		if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "zotio sync") {
			t.Fatalf("err = %v (exit %d), want precondition (exit 9) suggesting zotio sync", err, ExitCode(err))
		}
	})
}

// A destination that exists on the Web but is not yet synced locally passes
// the check; the live GET goes to the write target, not the read plane.
func TestImportApplyUnsyncedDestinationVerifiedOnWritePlane(t *testing.T) {
	seedImportApplyCollections(t, "C1")
	var mu sync.Mutex
	var collectionGets []string
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/collections/"):
			collectionGets = append(collectionGets, r.URL.Path)
			if path == "/collections/WEBTEST2" {
				_, _ = fmt.Fprint(w, `{"key":"WEBTEST2","data":{"key":"WEBTEST2","name":"Web only"}}`)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodGet && path == "/items/new":
			_, _ = fmt.Fprint(w, `{"itemType":"journalArticle","title":"","creators":[]}`)
		case r.Method == http.MethodPost && path == "/items":
			posts++
			_, _ = fmt.Fprintf(w, `{"success":{"0":"NEWKEY%02d"}}`, posts)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	manifestPath := writeImportApplyTestManifest(t, importApplyCollectionManifest(""))
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, srv.URL+"/users/0")}
	if _, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--to", "WEBTEST2", manifestPath}); err != nil {
		t.Fatalf("apply: %v stderr=%s", err, stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(collectionGets) != 1 || collectionGets[0] != "/users/0/collections/WEBTEST2" {
		t.Fatalf("collection GETs = %v, want one against the write target", collectionGets)
	}
}

// SaveItems commits every batch-mate inside the first entry's apply, so a
// failure limit could only relabel saved entries not_attempted.
func TestImportApplyConnectorRefusesMaxFailures(t *testing.T) {
	flags := importApplyConnectorTestFlags(t)
	flags.maxFailures = 1
	m := importApplyCollectionManifest("")
	m.Collection = ""
	fake, env, err := runImportApplyConnectorRun(t, context.Background(), m, flags, nil, "--attach-mode", "stored")
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--max-failures") {
		t.Fatalf("err = %v (exit %d), want usage refusal naming --max-failures", err, ExitCode(err))
	}
	if fake.requests != 0 || env.Result != nil {
		t.Fatalf("connector requests=%d result=%+v, want no request and no result", fake.requests, env.Result)
	}
}

// The refusal is local, so it precedes the destination check, which reads the
// library (ADR-0008: refused before any request). A manifest naming an
// unknown collection must still get the flag refusal, not a lookup failure.
func TestImportApplyConnectorRefusesMaxFailuresBeforeDestinationCheck(t *testing.T) {
	flags := importApplyConnectorTestFlags(t)
	flags.maxFailures = 1
	m := importApplyCollectionManifest("")
	m.Collection = "NOSUCH99"
	fake, _, err := runImportApplyConnectorRun(t, context.Background(), m, flags, nil, "--attach-mode", "stored")
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--max-failures") {
		t.Fatalf("err = %v (exit %d), want usage refusal naming --max-failures", err, ExitCode(err))
	}
	if fake.requests != 0 {
		t.Fatalf("connector requests = %d, want none", fake.requests)
	}
}

// An explicit fail-fast cannot hold either once SaveItems has carried every
// batch-mate, so it is refused instead of silently overridden. The whole root
// runs because --continue-on-error is a persistent root flag and the refusal
// reads whether the caller set it.
func TestImportApplyConnectorRefusesExplicitFailFast(t *testing.T) {
	seedImportApplyCollections(t)
	pdf := writeUploadFixture(t, "fail-fast.pdf", []byte("%PDF-1.4\nfail fast\n%%EOF"))
	manifestPath := writeImportApplyTestManifest(t, importManifest{
		SchemaVersion: importManifestSchemaVersion, Dir: filepath.Dir(pdf),
		Entries: []importManifestEntry{{
			Path: pdf, Action: "create", Status: "resolved", Title: "Paper A",
			Item: map[string]any{"itemType": "journalArticle", "title": "Paper A"},
		}},
	})
	fake := startImportApplySessionFake(t, "", nil)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:23119/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	root := newRootCmd(&rootFlags{})
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"import", "apply", "--attach-mode", "stored", "--via", "connector",
		"--continue-on-error=false", "--yes", "--json", manifestPath})
	err := root.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--continue-on-error=false") {
		t.Fatalf("err = %v (exit %d), want usage refusal naming --continue-on-error=false", err, ExitCode(err))
	}
	if fake.requests != 0 {
		t.Fatalf("connector requests = %d, want none before the refusal", fake.requests)
	}
}

// Cancelling after SaveItems cannot unsave anything. Every entry the session
// carried must report what happened to it, and be journaled, instead of
// not_attempted, which would hide a committed item from undo and invite a
// duplicating retry.
func TestImportApplyCancelAfterSaveItemsReportsDispatchedEntries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := importApplyCollectionManifest("")
	m.Collection = ""
	fake, env, err := runImportApplyConnectorRun(t, ctx, m, nil, func(fake *importApplySessionFake, _ map[string]string) {
		fake.onAttach = func(title string) {
			if title == "Paper C" {
				cancel()
			}
		}
	}, "--attach-mode", "stored")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancellation", err)
	}
	if fake.saveItems != 1 || env.Result == nil || len(env.Result.Items) != 3 {
		t.Fatalf("saveItems=%d env=%+v, want one SaveItems and three results", fake.saveItems, env)
	}
	first, second, third := env.Result.Items[0], env.Result.Items[1], env.Result.Items[2]
	if first.Status != "applied" || first.Key != "PARENTAA" || second.Status != "applied" || second.Key != "PARENTAB" {
		t.Fatalf("items = %+v / %+v, want entries 1 and 2 applied with their keys", first, second)
	}
	reason, _ := third.Reason.(map[string]any)
	if third.Status != "conflict" || reason["committed"] != true || reason["session"] == "" || reason["connector_key"] == "" {
		t.Fatalf("entry 3 = %+v, want a committed conflict carrying session and connector key", third)
	}
	if env.Result.Summary.NotAttempted != 0 {
		t.Fatalf("summary = %+v, want no entry reported not_attempted", env.Result.Summary)
	}
	journal, listErr := mutation.ListEntries(helpersTestJournalDir(t))
	if listErr != nil || len(journal) != 1 || len(journal[0].Ops) != 3 {
		t.Fatalf("journal = %+v err=%v, want one entry with three ops", journal, listErr)
	}
	ops := journal[0].Ops
	journaled, _ := ops[2].Reason.(map[string]any)
	if ops[1].Status != "applied" || ops[1].Key != "PARENTAB" || ops[2].Status != "conflict" || journaled["committed"] != true {
		t.Fatalf("journal ops = %+v, want entry 2 applied as PARENTAB and entry 3 a committed conflict", ops)
	}
}

// The shared session settles every batch-mate before their own ops run; a
// file that disappears afterwards changes nothing that was committed.
func TestImportApplySharedEntryKeepsOutcomeWhenFileLaterMissing(t *testing.T) {
	m := importApplyCollectionManifest("")
	m.Collection = ""
	_, env, err := runImportApplyConnectorRun(t, context.Background(), m, nil, func(fake *importApplySessionFake, paths map[string]string) {
		fake.onAttach = func(title string) {
			if title == "Paper C" {
				_ = os.Remove(paths["Paper B"])
			}
		}
	}, "--attach-mode", "stored")
	if err != nil {
		t.Fatalf("apply: %v env=%+v", err, env)
	}
	if second := env.Result.Items[1]; second.Status != "applied" || second.Key != "PARENTAB" {
		t.Fatalf("entry 2 = %+v, want its committed outcome applied as PARENTAB", second)
	}
}

// A reader that predates destinations accepts versions 1 and 2 only, so a
// manifest naming a collection must carry 3 to be refused there instead of
// applied unfiled; one without keeps 2 so those readers still apply it.
func TestImportManifestWithDestinationIsVersion3(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*importManifest)
		wantV float64
	}{
		{"no destination", func(*importManifest) {}, 2},
		{"manifest default", func(m *importManifest) { m.Collection = "C1" }, 3},
		{"entry override only", func(m *importManifest) { m.Entries[0].Collection = "C2" }, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := importApplyCollectionManifest("")
			m.Collection = ""
			tc.edit(&m)
			var buf bytes.Buffer
			if err := writeImportManifest(&buf, m); err != nil {
				t.Fatalf("write: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if raw["schema_version"] != tc.wantV {
				t.Fatalf("schema_version = %v, want %v", raw["schema_version"], tc.wantV)
			}
			got, err := readImportManifest("-", bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if got.Collection != m.Collection || got.Entries[0].Collection != m.Entries[0].Collection {
				t.Fatalf("read back %+v, want the destinations preserved", got)
			}
		})
	}
}

// serveConnectorLibraryRootFixture answers the two requests a destination-free
// stored connector session makes to file into the library root: the target
// tree lookup, and the filing request, which must name the root.
func serveConnectorLibraryRootFixture(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.URL.Path == "/connector/getSelectedCollection" {
		_, _ = w.Write([]byte(`{"libraryID":1,"targets":[{"id":"L1","name":"My Library","level":0},{"id":"C9","name":"Selected","level":1}]}`))
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Target != "L1" {
		t.Errorf("updateSession target = %q, want the library root L1", body.Target)
	}
	w.WriteHeader(http.StatusOK)
}

// An explicit --via connector must not turn into Web API writes.
func TestImportApplyRefusesConnectorForWebOnlyWrites(t *testing.T) {
	create := importManifestEntry{Action: "create", Status: "resolved", Title: "A", Item: map[string]any{"itemType": "book", "title": "A"}}
	attach := importManifestEntry{Action: "attach", MatchedKey: "ABCD2345", Path: "/tmp/a.pdf", Status: "resolved"}
	for _, tc := range []struct {
		name, mode string
		entry      importManifestEntry
		refused    bool
	}{
		{"create without a file", "none", create, true},
		{"create with a linked file", "linked-file", create, true},
		{"linked attach", "linked-file", attach, true},
		{"attach that does nothing", "none", attach, false},
	} {
		for _, yes := range []bool{false, true} {
			if yes && !tc.refused {
				continue
			}
			path := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{tc.entry}})
			_, _, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, via: "connector", yes: yes, maxChanges: -1}, []string{"--attach-mode", tc.mode, path})
			if refused := err != nil && ExitCode(err) == 2 && strings.Contains(err.Error(), "--via connector"); refused != tc.refused {
				t.Errorf("%s yes=%v: err = %v, want refused=%v", tc.name, yes, err, tc.refused)
			}
		}
	}
}

// A create without metadata is left out of the run; the user must hear of it.
func TestImportApplyWarnsAboutUnresolvedCreates(t *testing.T) {
	m := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{
		{Action: "skip"},
		{Action: "create", Status: "unresolved", IdentifierType: "doi", Identifier: "10.1/a"},
		{Action: "create", Item: map[string]any{"itemType": "book", "title": "No status"}},
	}}
	env, _, err := runImportApplyTestCmdWithFlags(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{writeImportApplyTestManifest(t, m)})
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(env.Warnings, "\n"); !strings.Contains(text, "2 manifest create(s) are not imported") || !strings.Contains(text, "entry 2, 3") {
		t.Fatalf("warnings = %q, want entries 2 and 3 named", text)
	}
}

func TestReadImportManifestRefusesOtherEncodings(t *testing.T) {
	_, err := readImportManifest("-", strings.NewReader("{\"schema_version\":2,\"entries\":[{\"action\":\"create\",\"title\":\"Caf\xe9\"}]}"))
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("err = %v, want a usage error about UTF-8", err)
	}
}

// A Web create is in the mirror at once: a second resolve before the next sync
// must find it, not propose it again.
func TestImportApplyMirrorsAWebCreate(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	cliTestSeedItemsStore(t, []json.RawMessage{json.RawMessage(`{"key":"OTHER001","data":{"key":"OTHER001","itemType":"book","title":"Other"}}`)})
	fake := newFakeZoteroUpload(t, "")
	mirrorWriteThrough = applyMirrorWriteThrough
	t.Cleanup(func() { mirrorWriteThrough = nil })
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Action: "create", Status: "resolved", Title: "Edited title",
		Item: map[string]any{"itemType": "journalArticle", "title": "Paper", "DOI": "10.1002/mirrored"},
	}}}
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, fake.srv.URL+"/users/0")}
	if env, stderr, err := runImportApplyTestCmdWithFlags(t, flags, []string{writeImportApplyTestManifest(t, manifest)}); err != nil {
		t.Fatalf("apply: %v; result=%+v; stderr=%s", err, env.Result, stderr)
	}
	db, err := openStoreForRead(context.Background(), "zotio")
	if err != nil || db == nil {
		t.Fatalf("open mirror: %v", err)
	}
	defer db.Close()
	idx, err := buildLibraryDOIIndex(context.Background(), db)
	if li := idx.byDOI["10.1002/mirrored"]; err != nil || li.key != "PARENTAB" {
		t.Fatalf("mirror entry = %+v (err %v), want PARENTAB", li, err)
	}
}

func TestImportApplyUnresolvedWarningKeepsTheGroup(t *testing.T) {
	m := importManifest{Entries: []importManifestEntry{{Action: "create"}}}
	if warning := importApplyUnresolvedWarning(&rootFlags{group: "5"}, m); !strings.Contains(warning, "zotio import resolve --group 5") {
		t.Fatalf("warning = %q, want the group selector", warning)
	}
}

// A missing file is found before the item is created without it.
func TestImportApplyLinkedFileNeedsTheFile(t *testing.T) {
	fake := newFakeZoteroUpload(t, "")
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Path: filepath.Join(t.TempDir(), "moved.pdf"), Action: "create", Status: "resolved", Title: "Moved",
		Item: map[string]any{"itemType": "journalArticle", "title": "Moved"},
	}}}
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, configPath: testConfigFile(t, fake.srv.URL+"/users/0")}
	env, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "linked-file", writeImportApplyTestManifest(t, manifest)})
	if err == nil || fake.parentSnapshot() != 0 {
		t.Fatalf("err = %v, env = %+v, parents = %d; want a failure and no item", err, env, fake.parentSnapshot())
	}
}

func TestImportApplyRefusesLinkedFilesInAGroup(t *testing.T) {
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{Action: "attach", MatchedKey: "ABCD2345", Path: "/tmp/a.pdf", Status: "resolved"}}}
	path := writeImportApplyTestManifest(t, manifest)
	flags := &rootFlags{asJSON: true, group: "5", maxChanges: -1}
	if _, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "linked-file", path}); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "group library") {
		t.Fatalf("err = %v, want a usage error about group libraries", err)
	}
}

func TestReadImportManifestAcceptsAByteOrderMark(t *testing.T) {
	m, err := readImportManifest("-", strings.NewReader(utf8BOM+`{"schema_version":2,"entries":[{"action":"skip"}]}`))
	if err != nil || len(m.Entries) != 1 {
		t.Fatalf("manifest = %+v, err = %v", m, err)
	}
}

// Every parent exists before the first file goes out, so the entries of a
// session share one read of the recent items. An entry that the shared read
// does not hold reads again at once.
func TestConfirmStoredConnectorKeysSharesTheRecentItems(t *testing.T) {
	const sourceURL = "https://example.org/paper.pdf"
	const wantMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	titles := []string{"Paper 2", "Paper 3", "Paper 4"}
	reads, visible := 0, 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/items/top") {
			reads++
			top := []any{}
			for _, title := range titles[:visible] {
				top = append(top, map[string]any{"key": "PARENTX" + title[len(title)-1:], "title": title, "itemType": "book", "dateAdded": time.Now().UTC().Format(time.RFC3339)})
			}
			_ = json.NewEncoder(w).Encode(top)
			return
		}
		_, _ = w.Write([]byte(`[{"key":"ATTACHX2","data":{"itemType":"attachment","md5":"` + wantMD5 + `","url":"` + sourceURL + `"}}]`))
	}))
	t.Cleanup(srv.Close)
	flags := confirmStoredKeysTestFlags(t, srv)
	ctx := context.WithValue(context.Background(), recentParentsKey{}, &recentParentsCache{})
	start := time.Now()
	for i, wantReads := range []int{1, 1, 2} {
		if i == 2 {
			visible = 3
		}
		receipt, _, _, err := confirmStoredConnectorKeys(ctx, flags, map[string]any{"title": titles[i], "itemType": "book"}, time.Now().Add(-time.Minute), map[string]bool{}, sourceURL, wantMD5)
		if err != nil || receipt.ParentKey != "PARENTX"+titles[i][6:] || reads != wantReads {
			t.Fatalf("%s = %q, err = %v after %d reads; want its key after %d", titles[i], receipt.ParentKey, err, reads, wantReads)
		}
	}
	if took := time.Since(start); took >= connectorReparentPollInterval {
		t.Errorf("took %v, want no wait before the second read", took)
	}
}
