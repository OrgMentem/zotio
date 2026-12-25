// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Fake Zotero Web API file-upload server covering the stored-attachment
// protocol: authorization, {exists:1}, full upload/register, write-token
// replay (412), quota (413), rate limit (429), and idempotent retries.

package cli

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // G501: mirrors the Zotero upload protocol's MD5 addressing.
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

type fakeUploadChild struct {
	Key         string
	LinkMode    string
	Filename    string
	Path        string
	Title       string
	ContentType string
	MD5         string
}

// fakeZoteroUpload implements just enough of the Zotero Web API for the
// stored-upload protocol, with counters for exactly-once assertions.
type fakeZoteroUpload struct {
	t  *testing.T
	mu sync.Mutex

	parentKey string
	children  []fakeUploadChild
	nextKey   int

	// behavior switches
	quotaOnAuth                    bool // 413 on upload authorization
	rateLimitOnce                  bool // one 429 before a successful authorization
	replayCreate                   bool // 412 on POST /items (write token already submitted)
	existsOnAuth                   bool // respond {exists:1} instead of an upload target
	storageReplyAfterContentLength bool
	storageChunkDelay              time.Duration // read the upload body slowly: 8 KiB, then this pause
	storageStall                   time.Duration // read nothing for this long, then answer
	rejectReusedTokens             bool          // 412 on a write token already used, as Zotero does, deleted object or not
	usedTokens                     map[string]bool
	dropRegisterResponse           string // "commit" or "lose": hang up on the registration request, committing it or not

	// observed traffic
	creates       int
	createTokens  []string
	parentCreates int
	authForms     []map[string]string
	uploads       int
	registers     int

	authorizedMD5 map[string]string // attachment key -> md5 pending registration
	srv           *httptest.Server
}

func newFakeZoteroUpload(t *testing.T, parentKey string) *fakeZoteroUpload {
	t.Helper()
	// The upload payload POST now goes through the public-IP dial guard; the
	// fake server is on loopback, so enable the sanctioned test escape.
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })
	f := &fakeZoteroUpload{t: t, parentKey: parentKey, authorizedMD5: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeZoteroUpload) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/users/0")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/children"):
		parent := strings.TrimSuffix(strings.TrimPrefix(path, "/items/"), "/children")
		if parent != f.parentKey {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 25
		}
		end := min(start+limit, len(f.children))
		if start > len(f.children) {
			start = len(f.children)
		}
		rows := make([]map[string]any, 0, end-start)
		for _, c := range f.children[start:end] {
			rows = append(rows, c.row())
		}
		_ = json.NewEncoder(w).Encode(rows)

	case r.Method == http.MethodGet && path == "/items/new":
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"itemType":"journalArticle","title":"","creators":[],"date":"","DOI":"","publicationTitle":""}`)

	case r.Method == http.MethodPost && path == "/items":
		token := r.Header.Get("Zotero-Write-Token")
		if f.rejectReusedTokens {
			if f.usedTokens[token] {
				http.Error(w, `{"error":"write token already submitted"}`, http.StatusPreconditionFailed)
				return
			}
			if f.usedTokens == nil {
				f.usedTokens = map[string]bool{}
			}
			f.usedTokens[token] = true
		}
		if f.replayCreate {
			http.Error(w, `{"error":"write token already submitted"}`, http.StatusPreconditionFailed)
			return
		}
		var items []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 {
			http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
			return
		}
		item := items[0]
		if item["itemType"] != "attachment" {
			f.parentCreates++
			f.parentKey = "PARENTAB"
			_, _ = fmt.Fprint(w, `{"success":{"0":"PARENTAB"}}`)
			return
		}
		linkMode, _ := item["linkMode"].(string)
		if (linkMode != "imported_file" && linkMode != "linked_file") || item["parentItem"] != f.parentKey {
			http.Error(w, `{"error":"unexpected item"}`, http.StatusBadRequest)
			return
		}
		f.creates++
		f.createTokens = append(f.createTokens, token)
		f.nextKey++
		key := fmt.Sprintf("ATT%d", f.nextKey)
		filename, _ := item["filename"].(string)
		itemPath, _ := item["path"].(string)
		title, _ := item["title"].(string)
		contentType, _ := item["contentType"].(string)
		f.children = append(f.children, fakeUploadChild{
			Key: key, LinkMode: linkMode, Filename: filename, Path: itemPath, Title: title, ContentType: contentType,
		})
		_, _ = fmt.Fprintf(w, `{"success":{"0":%q}}`, key)

	case r.Method == http.MethodPost && strings.HasPrefix(path, "/items/") && strings.HasSuffix(path, "/file"):
		key := strings.TrimSuffix(strings.TrimPrefix(path, "/items/"), "/file")
		child := f.findChild(key)
		if child == nil {
			http.Error(w, `{"error":"no such attachment"}`, http.StatusNotFound)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, `{"error":"bad form"}`, http.StatusBadRequest)
			return
		}
		if r.Header.Get("If-None-Match") != "*" {
			http.Error(w, `{"error":"precondition required"}`, http.StatusPreconditionRequired)
			return
		}
		if upload := r.PostForm.Get("upload"); upload != "" {
			// registration
			pending, ok := f.authorizedMD5[key]
			if !ok || upload != "UK-"+key {
				http.Error(w, `{"error":"unknown upload key"}`, http.StatusBadRequest)
				return
			}
			if f.dropRegisterResponse != "" {
				if f.dropRegisterResponse == "commit" {
					child.MD5 = pending
					delete(f.authorizedMD5, key)
					f.registers++
				}
				f.dropRegisterResponse = ""
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					f.t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close()
				return
			}
			child.MD5 = pending
			delete(f.authorizedMD5, key)
			f.registers++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// authorization
		if child.MD5 != "" {
			// If-None-Match: * against an attachment that already has a file.
			http.Error(w, `{"error":"file exists"}`, http.StatusPreconditionFailed)
			return
		}
		form := map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		f.authForms = append(f.authForms, form)
		if f.rateLimitOnce {
			f.rateLimitOnce = false
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{"error":"slow down"}`, http.StatusTooManyRequests)
			return
		}
		if f.quotaOnAuth {
			http.Error(w, `{"error":"quota exceeded"}`, http.StatusRequestEntityTooLarge)
			return
		}
		if f.existsOnAuth {
			child.MD5 = r.PostForm.Get("md5")
			_, _ = w.Write([]byte(`{"exists":1}`))
			return
		}
		f.authorizedMD5[key] = r.PostForm.Get("md5")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":         f.srv.URL + "/storage/" + key,
			"contentType": "application/octet-stream",
			"prefix":      "PRE:",
			"suffix":      ":SUF",
			"uploadKey":   "UK-" + key,
		})

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/storage/"):
		key := strings.TrimPrefix(r.URL.Path, "/storage/")
		if _, ok := f.authorizedMD5[key]; !ok {
			http.Error(w, "upload not authorized", http.StatusForbidden)
			return
		}
		if f.storageStall > 0 {
			time.Sleep(f.storageStall)
			f.uploads++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if f.storageChunkDelay > 0 {
			chunk := make([]byte, 8<<10)
			for {
				_, err := r.Body.Read(chunk)
				if err != nil {
					break
				}
				time.Sleep(f.storageChunkDelay)
			}
			f.uploads++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if f.storageReplyAfterContentLength {
			if _, err := io.CopyN(io.Discard, r.Body, r.ContentLength); err != nil {
				http.Error(w, "incomplete upload", http.StatusBadRequest)
				return

			}
			f.uploads++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/octet-stream" {
			f.t.Errorf("storage upload Content-Type = %q, want application/octet-stream", got)
		}
		body := new(bytes.Buffer)
		_, _ = body.ReadFrom(r.Body)
		payload := body.Bytes()
		if !bytes.HasPrefix(payload, []byte("PRE:")) || !bytes.HasSuffix(payload, []byte(":SUF")) {
			f.t.Errorf("storage payload missing prefix/suffix: %q", payload)
		}
		f.uploads++
		w.WriteHeader(http.StatusCreated)

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/items/"+f.parentKey):
		_, _ = fmt.Fprintf(w, `{"key":%q,"version":1,"data":{"key":%q,"version":1,"itemType":"book"}}`, f.parentKey, f.parentKey)

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/items/NPEABCDE"):
		http.NotFound(w, r)

	default:
		http.Error(w, fmt.Sprintf(`{"error":"unexpected %s %s"}`, r.Method, r.URL.Path), http.StatusInternalServerError)
	}
}

func (c fakeUploadChild) row() map[string]any {
	var md5Val any
	if c.MD5 != "" {
		md5Val = c.MD5
	}
	linkMode := c.LinkMode
	if linkMode == "" {
		linkMode = "imported_file"
	}
	return map[string]any{
		"key": c.Key,
		"data": map[string]any{
			"itemType":    "attachment",
			"linkMode":    linkMode,
			"filename":    c.Filename,
			"path":        c.Path,
			"title":       c.Title,
			"contentType": c.ContentType,
			"md5":         md5Val,
		},
	}
}

func (f *fakeZoteroUpload) findChild(key string) *fakeUploadChild {
	for i := range f.children {
		if f.children[i].Key == key {
			return &f.children[i]
		}
	}
	return nil
}

func (f *fakeZoteroUpload) snapshot() (creates, uploads, registers int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.uploads, f.registers
}

func (f *fakeZoteroUpload) parentSnapshot() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.parentCreates
}

func writeUploadFixture(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func setUploadTestEnv(t *testing.T, f *fakeZoteroUpload) {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", f.srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })
}

func runAttachmentsAdd(t *testing.T, flags *rootFlags, args []string) (mutation.Envelope, string, error) {
	t.Helper()
	cmd := newAttachmentsCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	var env mutation.Envelope
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
			t.Fatalf("decode mutation envelope %q: %v", out.String(), decodeErr)
		}
	}
	return env, errOut.String(), err
}

func applyFlags() *rootFlags {
	return &rootFlags{asJSON: true, yes: true, maxChanges: -1}
}

const uploadFixturePDF = "%PDF-1.4\nstored upload fixture body\n%%EOF\n"

func TestAttachmentsAddPreviewPlansWithoutDialing(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("preview: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Mode != "preview" || env.Result != nil || len(env.Plan.Operations) != 1 {
		t.Fatalf("env = %+v, want one previewed op", env)
	}
	got := fmt.Sprint(env.Plan.Operations[0].Changes[0].Add)
	if !strings.Contains(got, "stored -> paper.pdf") || !strings.Contains(got, "md5 ") {
		t.Fatalf("plan change = %q, want stored filename with md5 evidence", got)
	}
	creates, uploads, registers := f.snapshot()
	if creates+uploads+registers != 0 {
		t.Fatalf("preview dialed the server: creates=%d uploads=%d registers=%d", creates, uploads, registers)
	}
}

func TestAttachmentsAddStoredUploadsExactlyOnceAndRetryNoOps(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	pdf := []byte(uploadFixturePDF)
	path := writeUploadFixture(t, "paper.pdf", pdf)

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want one applied upload", env)
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "applied" || reason["item_key"] != "ATT1" || reason["upload"] != "uploaded" {
		t.Fatalf("result item = %+v, want applied ATT1 uploaded", item)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 1/1/1", creates, uploads, registers)
	}
	if len(f.createTokens) != 1 || len(f.createTokens[0]) != 32 {
		t.Fatalf("write token = %v, want one 32-char token", f.createTokens)
	}
	sum := md5.Sum(pdf) //nolint:gosec // G401: asserting the protocol's md5 form field.
	if got := f.authForms[0]["md5"]; got != hex.EncodeToString(sum[:]) {
		t.Fatalf("authorized md5 = %q, want fixture md5", got)
	}
	if f.authForms[0]["filesize"] != fmt.Sprint(len(pdf)) || f.authForms[0]["filename"] != "paper.pdf" || f.authForms[0]["mtime"] == "" {
		t.Fatalf("auth form = %+v, want filename/filesize/mtime", f.authForms[0])
	}

	// Identical retry must reconcile to a no-op: no new child, no new upload.
	env2, stderr2, err2 := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err2 != nil {
		t.Fatalf("retry: %v; stderr=%s", err2, stderr2)
	}
	if !env2.OK || env2.Result == nil || env2.Result.Summary.NoOp != 1 || env2.Result.Summary.Applied != 0 {
		t.Fatalf("retry env = %+v, want one no_op", env2)
	}
	retryReason, _ := env2.Result.Items[0].Reason.(map[string]any)
	if env2.Result.Items[0].Status != "no_op" || retryReason["item_key"] != "ATT1" {
		t.Fatalf("retry item = %+v, want no_op reusing ATT1", env2.Result.Items[0])
	}
	creates, uploads, registers = f.snapshot()
	if creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("retry traffic = creates:%d uploads:%d registers:%d, want unchanged 1/1/1", creates, uploads, registers)
	}
}
func pageTwoUploadChildren(match fakeUploadChild) []fakeUploadChild {
	children := make([]fakeUploadChild, 0, 26)
	for i := range 25 {
		children = append(children, fakeUploadChild{
			Key:      fmt.Sprintf("FILL%04d", i),
			LinkMode: "imported_file",
			Filename: fmt.Sprintf("other-%02d.pdf", i),
			MD5:      strings.Repeat(fmt.Sprintf("%x", i%16), 32),
		})
	}
	return append(children, match)
}

func TestAttachmentsAddStoredReconcilesBeyondFirstChildPage(t *testing.T) {
	pdf := []byte(uploadFixturePDF)
	digest := md5.Sum(pdf) //nolint:gosec // Zotero identifies stored files by MD5.
	md5hex := hex.EncodeToString(digest[:])
	for _, tc := range []struct {
		name          string
		match         fakeUploadChild
		wantStatus    string
		wantUpload    string
		wantErr       bool
		wantPayloads  int
		wantRegisters int
	}{
		{
			name:       "registered match is reused",
			match:      fakeUploadChild{Key: "MATCH001", Filename: "paper.pdf", MD5: md5hex},
			wantStatus: "no_op",
		},
		{
			name:          "pending match is resumed",
			match:         fakeUploadChild{Key: "MATCH002", Filename: "paper.pdf", Title: "paper.pdf", ContentType: "application/pdf"},
			wantStatus:    "applied",
			wantUpload:    "resumed",
			wantPayloads:  1,
			wantRegisters: 1,
		},
		{
			name:       "different content conflicts",
			match:      fakeUploadChild{Key: "MATCH003", Filename: "paper.pdf", MD5: strings.Repeat("f", 32)},
			wantStatus: "conflict",
			wantErr:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeZoteroUpload(t, "PARENTAB")
			f.children = pageTwoUploadChildren(tc.match)
			setUploadTestEnv(t, f)
			path := writeUploadFixture(t, "paper.pdf", pdf)

			env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v; stderr=%s", err, tc.wantErr, stderr)
			}
			if env.Result == nil || len(env.Result.Items) != 1 || env.Result.Items[0].Status != tc.wantStatus {
				t.Fatalf("result = %+v, want status %s", env.Result, tc.wantStatus)
			}
			if tc.wantStatus != "conflict" {
				reason, _ := env.Result.Items[0].Reason.(map[string]any)
				if reason["item_key"] != tc.match.Key {
					t.Fatalf("reason = %+v, want key %s", reason, tc.match.Key)
				}
				if tc.wantUpload != "" && reason["upload"] != tc.wantUpload {
					t.Fatalf("reason = %+v, want upload %s", reason, tc.wantUpload)
				}
			}
			creates, uploads, registers := f.snapshot()
			if creates != 0 || uploads != tc.wantPayloads || registers != tc.wantRegisters {
				t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 0/%d/%d",
					creates, uploads, registers, tc.wantPayloads, tc.wantRegisters)
			}
		})
	}
}

func TestAttachmentsAddLinkedReconcilesBeyondFirstChildPage(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	f.children = pageTwoUploadChildren(fakeUploadChild{
		Key: "MATCH004", LinkMode: "linked_file", Path: path,
	})

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path, "--attach-mode", "linked-file"})
	if err != nil {
		t.Fatalf("linked reconciliation: %v; stderr=%s", err, stderr)
	}
	if env.Result == nil || len(env.Result.Items) != 1 || env.Result.Items[0].Status != "no_op" {
		t.Fatalf("result = %+v, want linked no_op", env.Result)
	}
	creates, uploads, registers := f.snapshot()
	if creates+uploads+registers != 0 {
		t.Fatalf("linked reconciliation wrote: creates=%d uploads=%d registers=%d", creates, uploads, registers)
	}
}

// Storage may acknowledge immediately after it has received Content-Length
// bytes. A source that grows after preflight must fail before that early
// acknowledgement can authorize registration of a truncated, wrong envelope.
func TestRegisterStoredFileRefusesSourceGrownAfterPreflight(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.children = append(f.children, fakeUploadChild{Key: "ATT1", Filename: "paper.pdf"})
	original := []byte(uploadFixturePDF)
	req := uploadRequestFor(t, original)
	req.Filename = "paper.pdf"
	f.storageReplyAfterContentLength = true

	mutated := false
	httpClient := &http.Client{Transport: externalHTTPRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/storage/ATT1" && !mutated {
			mutated = true
			if err := os.WriteFile(req.Path, append(append([]byte(nil), original...), []byte(" trailing bytes")...), 0o600); err != nil {
				return nil, err
			}
		}
		return f.srv.Client().Transport.RoundTrip(r)
	})}
	err := registerStoredFile(context.Background(), &client.Client{BaseURL: f.srv.URL, HTTPClient: httpClient}, "ATT1", req, applyFlags())
	if err == nil || !strings.Contains(err.Error(), "grew after it was hashed") {
		t.Fatalf("err = %v, want source-growth refusal", err)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 0 || uploads != 0 || registers != 0 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 0/0/0", creates, uploads, registers)
	}
}

func TestAttachmentsAddResumesPendingChildWithoutDuplicateCreate(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	// A crashed earlier run created the child but never registered a file.
	f.children = append(f.children, fakeUploadChild{Key: "ATT9", Filename: "paper.pdf", Title: "paper.pdf", ContentType: "application/pdf"})
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("resume: %v; stderr=%s", err, stderr)
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "applied" || reason["item_key"] != "ATT9" || reason["upload"] != "resumed" {
		t.Fatalf("result item = %+v, want resumed ATT9", item)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 0 || uploads != 1 || registers != 1 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 0/1/1", creates, uploads, registers)
	}
}

func TestAttachmentsAddExistsShortCircuitsPayloadUpload(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.existsOnAuth = true
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("exists apply: %v; stderr=%s", err, stderr)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want applied via exists short-circuit", env)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 1 || uploads != 0 || registers != 0 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 1/0/0 (no payload after exists:1)", creates, uploads, registers)
	}
}

func TestAttachmentsAddConflictOnDifferentContentSameFilename(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.children = append(f.children, fakeUploadChild{Key: "USER1", Filename: "paper.pdf", MD5: "feedfacefeedfacefeedfacefeedface"})
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err == nil || !strings.Contains(err.Error(), "mutation incomplete") {
		t.Fatalf("err = %v, want mutation incomplete from conflict", err)
	}
	item := env.Result.Items[0]
	if item.Status != "conflict" || !strings.Contains(fmt.Sprint(item.Reason), "different content") || !strings.Contains(fmt.Sprint(item.Reason), "USER1") {
		t.Fatalf("result item = %+v, want conflict naming USER1", item)
	}
	creates, uploads, registers := f.snapshot()
	if creates+uploads+registers != 0 {
		t.Fatalf("conflict still wrote: creates=%d uploads=%d registers=%d", creates, uploads, registers)
	}
}

// A same-filename sibling with different content must not block reuse when a
// later sibling holds identical content: the MD5 match wins over the conflict
// regardless of row order, so an idempotent retry no-ops instead of forcing a
// manual cleanup.
func TestAttachmentsAddStoredReuseWinsOverEarlierConflict(t *testing.T) {
	pdf := []byte(uploadFixturePDF)
	digest := md5.Sum(pdf) //nolint:gosec // Zotero identifies stored files by MD5.
	md5hex := hex.EncodeToString(digest[:])
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.children = []fakeUploadChild{
		{Key: "USER1", Filename: "paper.pdf", MD5: "feedfacefeedfacefeedfacefeedface"},
		{Key: "ATT1", Filename: "paper.pdf", MD5: md5hex},
	}
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", pdf)

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("reuse despite earlier conflict: %v; stderr=%s", err, stderr)
	}
	if env.Result == nil || len(env.Result.Items) != 1 || env.Result.Items[0].Status != "no_op" {
		t.Fatalf("result = %+v, want one no_op reuse", env.Result)
	}
	reason, _ := env.Result.Items[0].Reason.(map[string]any)
	if reason["item_key"] != "ATT1" {
		t.Fatalf("reason = %+v, want reuse of ATT1, not the USER1 conflict", reason)
	}
	creates, uploads, registers := f.snapshot()
	if creates+uploads+registers != 0 {
		t.Fatalf("reuse still wrote: creates=%d uploads=%d registers=%d", creates, uploads, registers)
	}
}

func TestAttachmentsAddQuotaFailureIsActionable(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.quotaOnAuth = true
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err == nil {
		t.Fatalf("want quota failure, got success: %+v", env)
	}
	item := env.Result.Items[0]
	if item.Status != "failed" || !strings.Contains(fmt.Sprint(item.Reason), "storage quota") {
		t.Fatalf("result item = %+v, want failed with storage-quota message", item)
	}
	// The child exists but carries no file; the message must point at resumption.
	if !strings.Contains(fmt.Sprint(item.Reason), "retry resumes") {
		t.Fatalf("reason %q missing resume guidance", fmt.Sprint(item.Reason))
	}
}

func TestAttachmentsAddRateLimitedAuthorizationRetries(t *testing.T) {
	fastRetryBackoff(t)
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.rateLimitOnce = true
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("rate-limited apply: %v; stderr=%s", err, stderr)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want applied after 429 retry", env)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 1/1/1", creates, uploads, registers)
	}
}

func TestAttachmentsAddWriteTokenReplayReconcilesPendingChild(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	// First create succeeded server-side but the response was lost; the child
	// exists AND the write token is burned. The retry must reconcile, not 412-fail.
	f.mu.Lock()
	f.children = append(f.children, fakeUploadChild{Key: "ATT7", Filename: "other.pdf"})
	f.replayCreate = true
	f.mu.Unlock()

	// other.pdf does not match paper.pdf, so reconcile finds nothing, create
	// hits the replayed token, and the second reconcile still finds nothing:
	// this must surface as a conflict for review, never a duplicate create.
	env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err == nil {
		t.Fatalf("want conflict from burned write token, got %+v", env)
	}
	item := env.Result.Items[0]
	if item.Status != "conflict" || !strings.Contains(fmt.Sprint(item.Reason), "already submitted") {
		t.Fatalf("result item = %+v, want write-token conflict", item)
	}

	// With a matching pending child present, the same replay resolves to it.
	f.mu.Lock()
	f.children = append(f.children, fakeUploadChild{Key: "ATT8", Filename: "paper.pdf", Title: "paper.pdf", ContentType: "application/pdf"})
	f.mu.Unlock()
	env2, stderr2, err2 := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err2 != nil {
		t.Fatalf("replay resume: %v; stderr=%s", err2, stderr2)
	}
	item2 := env2.Result.Items[0]
	reason2, _ := item2.Reason.(map[string]any)
	if item2.Status != "applied" || reason2["item_key"] != "ATT8" {
		t.Fatalf("result item = %+v, want resumed ATT8", item2)
	}
	creates, _, _ := f.snapshot()
	if creates != 0 {
		t.Fatalf("creates = %d, want 0 (replay must never create)", creates)
	}
}

func TestAttachmentsAddMissingParentFailsWithNotFound(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "NPEABCDE", path})
	if err == nil {
		t.Fatalf("want missing-parent failure, got %+v", env)
	}
	item := env.Result.Items[0]
	if item.Status != "failed" || !strings.Contains(fmt.Sprint(item.Reason), "parent item NPEABCDE not found") {
		t.Fatalf("result item = %+v, want parent-not-found failure", item)
	}
}

func TestAttachmentsAddLinkedFileIsRetrySafeWithoutStorageUpload(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path, "--attach-mode", "linked-file"})
	if err != nil {
		t.Fatalf("linked apply: %v; stderr=%s", err, stderr)
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "applied" || reason["item_key"] != "ATT1" || reason["path"] != path {
		t.Fatalf("linked result = %+v", item)
	}

	retry, retryStderr, retryErr := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path, "--attach-mode", "linked-file"})
	if retryErr != nil {
		t.Fatalf("linked retry: %v; stderr=%s", retryErr, retryStderr)
	}
	retryItem := retry.Result.Items[0]
	if retryItem.Status != "no_op" {
		t.Fatalf("linked retry result = %+v", retryItem)
	}
	creates, uploads, registers := f.snapshot()
	if creates != 1 || uploads != 0 || registers != 0 || len(f.createTokens) != 1 || f.createTokens[0] == "" {
		t.Fatalf("traffic creates=%d uploads=%d registers=%d tokens=%v", creates, uploads, registers, f.createTokens)
	}
}

func TestNewLinkedFileRequestDoesNotBufferWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.pdf")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create large attachment: %v", err)
	}
	if err := file.Truncate(64 << 20); err != nil {
		_ = file.Close()
		t.Fatalf("truncate large attachment: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close large attachment: %v", err)
	}

	req, err := newLinkedFileRequest("PARENTAB", path, "")
	if err != nil {
		t.Fatalf("new linked request: %v", err)
	}
	if req.Size != 0 || req.MD5 != "" {
		t.Fatalf("linked request measured upload data: size=%d md5=%q", req.Size, req.MD5)
	}
}

// uploadRequestFor writes a payload to disk and describes it the way the plan
// phase would, so upload tests exercise the same reopen-from-disk path
// production uses.
func uploadRequestFor(t *testing.T, payload []byte) storedUploadRequest {
	t.Helper()
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := md5.Sum(payload) //nolint:gosec // G401: mirrors Zotero's upload protocol.
	return storedUploadRequest{
		Path:     path,
		Filename: "payload.bin",
		Size:     info.Size(),
		MD5:      hex.EncodeToString(digest[:]),
		MtimeMS:  info.ModTime().UnixMilli(),
	}
}

func TestStoredAttachmentContentTypeRequiresPDFMagic(t *testing.T) {
	if got := storedAttachmentContentType("paper.pdf", []byte("<html>not a PDF</html>")); got == "application/pdf" {
		t.Fatalf("content type = %q, want non-PDF for a .pdf name without PDF magic", got)
	}
	if got := storedAttachmentContentType("paper.pdf", []byte("%PDF-1.7\nbody")); got != "application/pdf" {
		t.Fatalf("content type = %q, want application/pdf for PDF magic", got)
	}
	if got := storedAttachmentContentType("page.html", []byte("<!DOCTYPE html><html></html>")); got != "text/html" {
		t.Fatalf("content type = %q, want the bare text/html", got)
	}
	if got := storedAttachmentContentType("Book.EPUB", []byte("PK\x03\x04\n\x00")); got != "application/epub+zip" {
		t.Fatalf("content type = %q, want application/epub+zip for a ZIP named .epub", got)
	}
}

func TestPostUploadPayloadGuardsPrivateDials(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(false)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	err := postUploadPayload(context.Background(), &client.Client{}, "https://127.0.0.1:1/upload", "", "", "", uploadRequestFor(t, []byte("payload")))
	if err == nil || !strings.Contains(err.Error(), "local or private") {
		t.Fatalf("private upload error = %v, want dial-time local/private rejection", err)
	}
}

func TestPostUploadPayloadAllowsLoopbackTestEscape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	if err := postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/upload", "", "", "", uploadRequestFor(t, []byte("payload"))); err != nil {
		t.Fatalf("loopback upload with test escape: %v", err)
	}
}

// A signed HTTPS upload must not follow a 307/308 down to plaintext HTTP:
// the transport would reopen the file and replay the whole envelope there.
func TestPostUploadPayloadRefusesHTTPSToHTTPRedirect(t *testing.T) {
	plainHit := make(chan string, 1)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		plainHit <- string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, plain.URL+"/replay?signature=secret", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(secure.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	err := postUploadPayload(context.Background(), &client.Client{HTTPClient: secure.Client()}, secure.URL+"/upload", "", "", "", uploadRequestFor(t, []byte("private attachment bytes")))
	if err == nil {
		t.Fatal("upload followed an https-to-http redirect, want an error")
	}
	if strings.Contains(err.Error(), "signature=secret") {
		t.Errorf("error %q quotes the redirect target's signed query", err)
	}
	select {
	case body := <-plainHit:
		t.Fatalf("plaintext target received the upload body %q", body)
	default:
	}
}

func TestPostUploadPayloadFollowsSameSchemeRedirect(t *testing.T) {
	var gotBody string
	srv := httptest.NewTLSServer(nil)
	t.Cleanup(srv.Close)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.WriteHeader(http.StatusNoContent)
	})
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	if err := postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/upload", "", "", "", uploadRequestFor(t, []byte("payload"))); err != nil {
		t.Fatalf("https upload redirected within https: %v", err)
	}
	if gotBody != "payload" {
		t.Errorf("redirected body = %q, want %q", gotBody, "payload")
	}
}

// The envelope is streamed rather than concatenated into a second full-size
// buffer, so the bytes on the wire and the declared length both have to stay
// exactly what a single-buffer body produced -- storage backends reject a
// chunked upload, and net/http cannot size a MultiReader on its own.
func TestPostUploadPayloadSendsTheWholeEnvelopeWithADeclaredLength(t *testing.T) {
	prefix, data, suffix := "--boundary\r\n\r\n", []byte("file-contents"), "\r\n--boundary--\r\n"
	var gotBody []byte
	var gotLength int64
	var gotEncoding []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		gotBody, gotLength, gotEncoding = body, r.ContentLength, r.TransferEncoding
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	if err := postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/upload", "text/plain", prefix, suffix, uploadRequestFor(t, data)); err != nil {
		t.Fatalf("upload: %v", err)
	}

	want := prefix + string(data) + suffix
	if string(gotBody) != want {
		t.Errorf("body = %q, want %q", gotBody, want)
	}
	if gotLength != int64(len(want)) {
		t.Errorf("Content-Length = %d, want %d", gotLength, len(want))
	}
	if len(gotEncoding) != 0 {
		t.Errorf("Transfer-Encoding = %v, want none (storage rejects chunked)", gotEncoding)
	}
}

func TestAttachmentsAddUsageValidation(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	if _, _, err := runAttachmentsAdd(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{"add", "PARENTAB", path, "--attach-mode", "copy"}); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--attach-mode must be stored or linked-file") {
		t.Fatalf("mode err = %v, want mode usage error", err)
	}
	if _, _, err := runAttachmentsAdd(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{"add", "../etc", path}); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "invalid Zotero item key") {
		t.Fatalf("key err = %v, want invalid-key usage error", err)
	}
	if _, _, err := runAttachmentsAdd(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{"add", "PARENTAB", filepath.Join(t.TempDir(), "missing.pdf")}); err == nil || ExitCode(err) != 2 {
		t.Fatalf("missing file err = %v, want usage error", err)
	}
	empty := writeUploadFixture(t, "empty.pdf", nil)
	if _, _, err := runAttachmentsAdd(t, &rootFlags{asJSON: true, maxChanges: -1}, []string{"add", "PARENTAB", empty}); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("empty file err = %v, want usage error", err)
	}
}

// The import-apply stored-attach route shares the uploader end to end.
func TestImportApplyStoredAttachUploadsAndRetryNoOps(t *testing.T) {
	fastRetryBackoff(t)
	f := newFakeZoteroUpload(t, "MATCH1")
	setUploadTestEnv(t, f)
	pdfPath := writeUploadFixture(t, "attach.pdf", []byte(uploadFixturePDF))

	manifest := importApplyTestManifest()
	manifest.Entries = []importManifestEntry{{
		Path:       pdfPath,
		Action:     "attach",
		Status:     "resolved",
		MatchedKey: "MATCH1",
		Title:      "Attach Paper",
	}}
	manifestPath := writeImportApplyTestManifest(t, manifest)

	env, stderr, err := runImportApplyTestCmdWithFlags(t, applyFlags(), []string{"--attach-mode", "stored", manifestPath})
	if err != nil {
		t.Fatalf("stored attach apply: %v; stderr=%s", err, stderr)
	}
	if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want one applied stored attach", env)
	}
	reason, _ := env.Result.Items[0].Reason.(map[string]any)
	if reason["item_key"] != "ATT1" {
		t.Fatalf("result = %+v, want uploaded child ATT1", env.Result.Items[0])
	}
	creates, uploads, registers := f.snapshot()
	if creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want 1/1/1", creates, uploads, registers)
	}

	env2, stderr2, err2 := runImportApplyTestCmdWithFlags(t, applyFlags(), []string{"--attach-mode", "stored", manifestPath})
	if err2 != nil {
		t.Fatalf("stored attach retry: %v; stderr=%s", err2, stderr2)
	}
	if env2.Result == nil || env2.Result.Summary.NoOp != 1 || env2.Result.Summary.Applied != 0 {
		t.Fatalf("retry env = %+v, want one no_op", env2)
	}
	creates, uploads, registers = f.snapshot()
	if creates != 1 || uploads != 1 || registers != 1 {
		t.Fatalf("retry traffic = creates:%d uploads:%d registers:%d, want unchanged", creates, uploads, registers)
	}
}

// The plan phase used to hold the whole file so the upload could send it, and
// then copied it again to build the envelope. A stored upload of a 64 MB PDF
// cost that twice in resident memory; size and mtime describe the payload just
// as well, and the bytes are re-read from disk when they are sent.
func TestNewStoredUploadRequestDoesNotRetainFileContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.pdf")
	if err := os.WriteFile(path, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(64 << 20); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	req, err := newStoredUploadRequest("PARENTAB", path, "")
	if err != nil {
		t.Fatalf("new stored request: %v", err)
	}
	runtime.ReadMemStats(&after)

	if req.Size != 64<<20 {
		t.Errorf("Size = %d, want the file size", req.Size)
	}
	if req.MD5 == "" {
		t.Error("MD5 was not computed")
	}
	// Generous margin: the point is that allocation does not scale with the
	// file, not that hashing is allocation-free.
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
		t.Errorf("planning allocated %d bytes for a %d-byte file; contents are being retained", grew, req.Size)
	}
}

// The digest the server authorizes is computed at plan time. Streaming from
// disk at send time means an edit in between would upload bytes that do not
// match their own MD5, registering a file the server believes it verified.
func TestPostUploadPayloadRefusesAFileChangedAfterHashing(t *testing.T) {
	uploaded := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploaded = true
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	req := uploadRequestFor(t, []byte("original contents"))
	if err := os.WriteFile(req.Path, []byte("contents rewritten after hashing"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/upload", "", "", "", req)
	if err == nil || !strings.Contains(err.Error(), "changed after it was hashed") {
		t.Fatalf("err = %v, want a staleness refusal", err)
	}
	if uploaded {
		t.Error("mismatched bytes were sent to storage")
	}
}

func TestPostUploadPayloadRefusesSourceShrunkAfterPreflight(t *testing.T) {
	req := uploadRequestFor(t, []byte("original contents"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	mutated := false
	httpClient := &http.Client{Transport: externalHTTPRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !mutated {
			mutated = true
			if err := os.Truncate(req.Path, req.Size-1); err != nil {
				return nil, err
			}
		}
		return srv.Client().Transport.RoundTrip(r)
	})}
	err := postUploadPayload(context.Background(), &client.Client{HTTPClient: httpClient}, srv.URL+"/upload", "", "", "", req)
	if err == nil || !strings.Contains(err.Error(), "shrank after it was hashed") {
		t.Fatalf("err = %v, want a clear source-shrink refusal", err)
	}
}

// Size and mtime are only a fast preflight check. An attacker or a fast
// same-size rewrite can preserve both, so storage must never accept the
// complete body unless the streamed bytes retain the plan-time MD5.
func TestPostUploadPayloadRejectsSameMetadataDifferentContent(t *testing.T) {
	original := []byte("first-content")
	rewritten := []byte("later-content")
	if len(original) != len(rewritten) {
		t.Fatal("test fixture must preserve size")
	}

	req := uploadRequestFor(t, original)
	info, err := os.Stat(req.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(req.Path, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(req.Path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(req.Path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != req.Size || after.ModTime().UnixMilli() != req.MtimeMS {
		t.Fatalf("test rewrite metadata = size %d mtime %d, want size %d mtime %d", after.Size(), after.ModTime().UnixMilli(), req.Size, req.MtimeMS)
	}

	var mu sync.Mutex
	stored := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		mu.Lock()
		stored = readErr == nil && bytes.Equal(body, rewritten)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	err = postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/upload", "", "", "", req)
	if err == nil || !strings.Contains(err.Error(), "does not match authorized MD5") {
		t.Fatalf("err = %v, want streamed-digest refusal", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if stored {
		t.Error("mismatched bytes reached storage as a complete payload")
	}
}

// Redirects replay the request body through GetBody. The file can change
// after the first attempt, so every replay needs its own streamed digest.
func TestPostUploadPayloadRejectsChangedRedirectReplay(t *testing.T) {
	original := []byte("first-content")
	rewritten := []byte("later-content")
	req := uploadRequestFor(t, original)
	info, err := os.Stat(req.Path)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	replayStored := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil || !bytes.Equal(body, original) {
				t.Errorf("first body = %q, read error = %v", body, readErr)
			}
			if err := os.WriteFile(req.Path, rewritten, 0o600); err != nil {
				t.Errorf("rewrite source: %v", err)
			}
			if err := os.Chtimes(req.Path, info.ModTime(), info.ModTime()); err != nil {
				t.Errorf("restore source mtime: %v", err)
			}
			http.Redirect(w, r, "/replay", http.StatusTemporaryRedirect)
		case "/replay":
			body, readErr := io.ReadAll(r.Body)
			mu.Lock()
			replayStored = readErr == nil && bytes.Equal(body, rewritten)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	err = postUploadPayload(context.Background(), &client.Client{HTTPClient: srv.Client()}, srv.URL+"/first", "", "", "", req)
	if err == nil || !strings.Contains(err.Error(), "does not match authorized MD5") {
		t.Fatalf("err = %v, want replay digest refusal", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if replayStored {
		t.Error("redirect replay sent the changed file as a complete payload")
	}
}

func journaledOps(t *testing.T) []mutation.JournalOp {
	t.Helper()
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil {
		t.Fatalf("list journal entries: %v", err)
	}
	var ops []mutation.JournalOp
	for _, entry := range entries {
		ops = append(ops, entry.Ops...)
	}
	return ops
}

// A registration whose response is lost may or may not have committed. When the
// write plane shows the file registered, the upload succeeded and reads as such.
func TestAttachmentsAddLostRegistrationResponseReconcilesCommittedFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.dropRegisterResponse = "commit"
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("lost registration response that had committed: %v; stderr=%s", err, stderr)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want applied: the write plane shows the file registered", env)
	}
	ops := journaledOps(t)
	if len(ops) != 1 || ops[0].Status != "applied" {
		t.Fatalf("journal ops = %+v, want the committed upload recorded as applied", ops)
	}

	env, stderr, err = runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil || env.Result == nil || env.Result.Items[0].Status != "no_op" {
		t.Fatalf("retry = %+v, err=%v, stderr=%s; want no_op", env, err, stderr)
	}
	if creates, uploads, _ := f.snapshot(); creates != 1 || uploads != 1 {
		t.Fatalf("retry wrote again: creates=%d uploads=%d, want 1/1", creates, uploads)
	}
}

// When the write plane cannot confirm the registration, the run must neither
// claim the file is unregistered nor vanish from the journal: the child it
// created is a committed write.
func TestAttachmentsAddUnconfirmedRegistrationKeepsCommittedChildInJournal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.dropRegisterResponse = "lose"
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err == nil {
		t.Fatalf("want an error for an unconfirmed registration, got %+v", env)
	}
	if strings.Contains(err.Error(), "is not registered") {
		t.Fatalf("error %q states a definite unregistered state the lost response does not establish", err)
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "conflict" || reason["item_key"] != "ATT1" || reason["committed"] != true {
		t.Fatalf("result item = %+v, want a committed conflict naming child ATT1", item)
	}
	ops := journaledOps(t)
	if len(ops) != 1 {
		t.Fatalf("journal ops = %+v, want the run recorded once", ops)
	}
	journalReason, _ := ops[0].Reason.(map[string]any)
	if journalReason["item_key"] != "ATT1" || journalReason["parent_key"] != "PARENTAB" {
		t.Fatalf("journaled reason = %+v, want parent PARENTAB and child ATT1", ops[0].Reason)
	}

	// The retry resumes the pending child rather than creating a second one.
	env, stderr, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("retry = %+v, err=%v, stderr=%s; want applied", env, err, stderr)
	}
	if creates, _, _ := f.snapshot(); creates != 1 {
		t.Fatalf("retry created a second child: creates=%d", creates)
	}
}

// A quota refusal after the child was created leaves that child on the server.
// It is a committed write and must stay in the journal.
func TestAttachmentsAddQuotaFailureKeepsCreatedChildInJournal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.quotaOnAuth = true
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

	if _, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path}); err == nil {
		t.Fatal("want quota failure")
	}
	ops := journaledOps(t)
	if len(ops) != 1 || ops[0].Status != "failed" {
		t.Fatalf("journal ops = %+v, want one failed op recorded for the created child", ops)
	}
	reason, _ := ops[0].Reason.(map[string]any)
	if reason["item_key"] != "ATT1" || reason["committed"] != true {
		t.Fatalf("journaled reason = %+v, want the created child ATT1 as committed evidence", ops[0].Reason)
	}
}

// The upload body is a bulk transfer whose duration scales with the file, so it
// must not be held to --timeout as a whole. A slow but moving transfer
// completes; only a stalled one is abandoned, and the error names --timeout.
func TestAttachmentsAddSlowUploadOutlivesRequestTimeout(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.storageChunkDelay = 12 * time.Millisecond
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "big.bin", bytes.Repeat([]byte("zotio-upload-"), 2<<20/13))

	flags := applyFlags()
	flags.timeout = time.Second
	start := time.Now()
	env, stderr, err := runAttachmentsAdd(t, flags, []string{"add", "PARENTAB", path})
	if err != nil {
		t.Fatalf("slow upload under --timeout 1s: %v; stderr=%s", err, stderr)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second {
		t.Fatalf("upload took %s; the stub must outlast --timeout for this test to prove anything", elapsed)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("env = %+v, want applied", env)
	}
}

func TestAttachmentsAddStalledUploadIsAbandonedAtTheIdleBound(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	f.storageStall = 4 * time.Second
	setUploadTestEnv(t, f)
	// Larger than the socket buffers, so the client blocks mid-body.
	path := writeUploadFixture(t, "big.bin", bytes.Repeat([]byte("x"), 64<<20))

	flags := applyFlags()
	flags.timeout = time.Second
	start := time.Now()
	env, _, err := runAttachmentsAdd(t, flags, []string{"add", "PARENTAB", path})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("stalled upload succeeded")
	}
	if got := fmt.Sprint(env.Result.Items[0].Reason); !strings.Contains(got, "--timeout") {
		t.Fatalf("failure reason %q does not point at --timeout", got)
	}
	if elapsed > 3500*time.Millisecond {
		t.Fatalf("stalled upload took %s to fail, want about the 1s idle bound", elapsed)
	}
}

// terminalCapture is a stdout that isTerminal treats as a terminal while the
// test reads what was written.
type terminalCapture struct {
	bytes.Buffer
	tty *os.File
}

func (c *terminalCapture) Unwrap() io.Writer { return c.tty }

// The terminal preview is what the operator approves. It must show the file and
// the route, and tell a cloud upload from a connector upload (which creates and
// trashes a temporary item) and from a linked path, without --json.
func TestAttachmentsAddTerminalPreviewDescribesFileAndRoute(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer tty.Close()

	for _, tc := range []struct {
		name  string
		via   string
		args  []string
		wants []string
	}{
		{"stored web", "", []string{"add", "PARENTAB", path},
			[]string{path, "bytes, md5 ", "stored", "Zotero Web API upload", "cloud storage"}},
		{"stored connector", "connector", []string{"add", "PARENTAB", path},
			[]string{path, "bytes, md5 ", "stored", "temporary parent", "trashes the temporary parent"}},
		{"linked file", "", []string{"add", "PARENTAB", path, "--attach-mode", "linked-file"},
			[]string{path, "linked-file", "no bytes are uploaded"}},
		// papio passes the pre-0.30 flag name; it must keep selecting the mode.
		{"legacy --mode alias", "", []string{"add", "PARENTAB", path, "--mode", "linked-file"},
			[]string{path, "linked-file", "no bytes are uploaded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &terminalCapture{tty: tty}
			cmd := newAttachmentsCmd(&rootFlags{maxChanges: -1, via: tc.via})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetOut(out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("preview: %v", err)
			}
			for _, want := range tc.wants {
				if !strings.Contains(out.String(), want) {
					t.Errorf("preview lacks %q:\n%s", want, out.String())
				}
			}
		})
	}
}

// Zotero answers any reuse of a write token with 412, deleted object or not.
// Deleting an attachment and adding the same file again is a deliberate
// re-create, not a lost response, and must not be refused for review.
func TestAttachmentsAddAfterDeletingTheAttachmentMintsANewToken(t *testing.T) {
	for _, mode := range []string{"stored", "linked-file"} {
		t.Run(mode, func(t *testing.T) {
			f := newFakeZoteroUpload(t, "PARENTAB")
			f.rejectReusedTokens = true
			setUploadTestEnv(t, f)
			path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
			args := []string{"add", "PARENTAB", path, "--attach-mode", mode}

			if env, stderr, err := runAttachmentsAdd(t, applyFlags(), args); err != nil || env.Result.Summary.Applied != 1 {
				t.Fatalf("first add: %+v, %v, %s", env, err, stderr)
			}
			// The operator deletes the attachment in Zotero.
			f.mu.Lock()
			f.children = nil
			f.mu.Unlock()

			env, stderr, err := runAttachmentsAdd(t, applyFlags(), args)
			if err != nil {
				t.Fatalf("re-add after delete: %v; stderr=%s", err, stderr)
			}
			if env.Result == nil || env.Result.Summary.Applied != 1 {
				t.Fatalf("re-add = %+v, want applied", env)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.creates != 2 || len(f.children) != 1 {
				t.Fatalf("creates=%d children=%d, want the deleted attachment re-created once", f.creates, len(f.children))
			}
			if len(f.createTokens) != 2 || f.createTokens[0] == f.createTokens[1] {
				t.Fatalf("create tokens = %v, want two accepted creates under distinct tokens", f.createTokens)
			}
		})
	}
}

// The storage precondition runs before the command maps the deprecated --mode
// onto --attach-mode, so it must read the legacy flag itself: papio's
// `--mode linked-file` uploads nothing and must not be refused as a stored
// upload on a WebDAV library.
func TestAttachmentsAddStoragePreconditionReadsLegacyModeFlag(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		wantStored bool
	}{
		{nil, true},
		{[]string{"--attach-mode", "linked-file"}, false},
		{[]string{"--mode", "linked-file"}, false},
		{[]string{"--mode", "stored"}, true},
	} {
		cmd := newAttachmentsAddCmd(&rootFlags{})
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatalf("parse %v: %v", tc.args, err)
		}
		if got := commandRequestsStoredUpload(cmd); got != tc.wantStored {
			t.Errorf("args %v: requests stored upload = %v, want %v", tc.args, got, tc.wantStored)
		}
	}
}
