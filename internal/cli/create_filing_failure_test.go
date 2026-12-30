// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// filingFailureRun is one command run against a desktop that saves the item and
// may refuse to file it.
type filingFailureRun struct {
	env     mutation.Envelope
	err     error
	stderr  string
	journal []mutation.JournalEntry // raw lines: checkpoints, then the final record
	itemGET int32                   // reads of /items, which only a mirror refresh makes
	// rerun runs the same command again and returns the saves of both runs.
	rerun func() (saves int, err error)
}

const filingFailureCollection = "ABCD2345"

// moveCommand is the recovery command that a filing warning gives.
func moveCommand(keys ...string) string {
	quoted := make([]string, len(keys))
	for i, key := range keys {
		quoted[i] = shellQuotePath(key)
	}
	return "zotio items move " + strings.Join(quoted, " ") + " --to " + shellQuotePath(filingFailureCollection) + " --group="
}

// answerFiling replaces the desktop's answer to updateSession, which still
// reaches the fake. Call it from prepare.
func answerFiling(status int, body io.Reader) {
	next := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if err == nil && r.URL.Path == "/connector/updateSession" {
			_ = resp.Body.Close()
			resp.StatusCode, resp.Body = status, io.NopCloser(body)
		}
		return resp, err
	})
}

func runWithDesktopFiling(t *testing.T, name string, prepare func(*localZoteroFake, *rootFlags)) filingFailureRun {
	t.Helper()
	fake := startLocalZoteroFake(t)
	var run filingFailureRun
	desktop := http.DefaultTransport // the fake's; startLocalZoteroFake restores the original
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch r.URL.Path {
		case "/connector/hasAttachmentResolvers":
			body = "false"
		case "/users/0/collections/" + filingFailureCollection:
			body = `{"key":"ABCD2345","data":{"key":"ABCD2345","name":"Team"}}`
		case "/api/users/0/items":
			atomic.AddInt32(&run.itemGET, 1)
			body = "[]"
		case "/connector/saveStandaloneAttachment":
			_, _ = io.Copy(io.Discard, r.Body)
			fake.mu.Lock()
			fake.saveItems++
			fake.saved = append(fake.saved, map[string]any{"title": "Filed Paper", "itemType": "book"})
			fake.mu.Unlock()
			status, body = http.StatusCreated, `{"canRecognize":true}`
		case "/connector/getRecognizedItem":
			body = `{"title":"Filed Paper","itemType":"book"}`
		default:
			return desktop.RoundTrip(r)
		}
		return &http.Response{
			StatusCode: status, Header: http.Header{"Last-Modified-Version": {"1"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}, nil
	})
	crossRef := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"message":{"type":"journal-article","title":["Filed Paper"],"DOI":"10.1234/filed"}}`)
	}))
	t.Cleanup(crossRef.Close)
	withBase(t, &enrichCrossRefBase, crossRef.URL)

	// Write-through needs a mirror that something has synced before.
	seedWriteThroughItem(t, "OTHER234", `{"key":"OTHER234","version":1,"data":{"key":"OTHER234","itemType":"book","title":"Synced"}}`)
	oldMirror, oldJournal, oldOutcome := mirrorWriteThrough, mutationJournalRecorder, mutationOutcomeRecorder
	mirrorWriteThrough, mutationJournalRecorder, mutationOutcomeRecorder = applyMirrorWriteThrough, recordMutationJournal, recordMutationOutcome
	t.Cleanup(func() {
		mirrorWriteThrough, mutationJournalRecorder, mutationOutcomeRecorder = oldMirror, oldJournal, oldOutcome
	})

	flags := fake.flags(t, "connector")
	if name == "items create" {
		flags.connectorTarget = "C1" // the target of ABCD2345
	}
	prepare(fake, flags)
	item := map[string]any{"itemType": "book", "title": "Filed Paper"}
	var cmd *cobra.Command
	var stdin string
	var args []string
	switch name {
	case "items new":
		cmd, stdin = newItemsNewCmd(flags), `{"title":"Filed Paper"}`
		args = []string{"--item-type", "book", "--stdin", "--to", filingFailureCollection}
	case "items create":
		cmd = newItemsCreateCmd(flags)
		args = []string{"--items", `{"itemType":"book","title":"Filed Paper","collections":["ABCD2345"]}`}
	case "import doi":
		cmd, args = newImportDoiCmd(flags), []string{"10.1234/filed", "--to", filingFailureCollection}
	case "import doi --fetch-pdf":
		cmd, args = newImportDoiCmd(flags), []string{"10.1234/filed", "--to", filingFailureCollection, "--fetch-pdf"}
	case "import url":
		cmd, args = newImportUrlCmd(flags), []string{"https://doi.org/10.1234/filed", "--to", filingFailureCollection}
	case "import apply --fetch-pdf":
		cmd = newImportApplyCmd(flags)
		args = []string{"--fetch-pdf", "--to", filingFailureCollection, writeImportApplyTestManifest(t, importManifest{
			SchemaVersion: importManifestSchemaVersion,
			Entries:       []importManifestEntry{{Path: "/tmp/paper.pdf", Action: "create", Status: "resolved", Title: "Filed Paper", Item: item}},
		})}
	case "import apply stored":
		cmd = newImportApplyCmd(flags)
		args = []string{"--attach-mode", "stored", "--to", filingFailureCollection, writeImportApplyTestManifest(t, importManifest{
			SchemaVersion: importManifestSchemaVersion,
			Entries: []importManifestEntry{{Path: writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF)),
				Action: "create", Status: "resolved", Title: "Filed Paper", Item: item}},
		})}
	case "import apply recognize":
		cmd = newImportApplyCmd(flags)
		args = []string{"--to", filingFailureCollection, writeImportApplyTestManifest(t, importManifest{
			SchemaVersion: importManifestSchemaVersion,
			Entries: []importManifestEntry{{Path: writeUploadFixture(t, "scan.pdf", []byte(uploadFixturePDF)),
				Classification: "unidentified", Action: "recognize", Status: "unresolved", Title: "Scan"}},
		})}
	case "import pdf":
		cmd = newImportPDFCmd(flags)
		args = []string{writeUploadFixture(t, "scan.pdf", []byte(uploadFixturePDF)), "--to", filingFailureCollection}
	case "import file":
		path := filepath.Join(t.TempDir(), "one.bib")
		if err := os.WriteFile(path, []byte("@book{k, title={Filed Paper}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd, args = newImportFileCmd(flags), []string{path, "--to", filingFailureCollection}
	default:
		t.Fatalf("unknown command %q", name)
	}
	var out, errOut bytes.Buffer
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	run.err = cmd.ExecuteContext(context.Background())
	run.stderr = errOut.String()
	run.rerun = func() (int, error) {
		err := cmd.ExecuteContext(context.Background())
		return fake.saveItems, err
	}
	if err := json.Unmarshal(out.Bytes(), &run.env); err != nil {
		t.Fatalf("decode envelope: %v; stdout=%s err=%v", err, out.String(), run.err)
	}
	want := cmp.Or(flags.connectorTarget, "C1")
	if fake.saveItems != 1 || len(fake.targets) != 1 || fake.targets[0] != want {
		t.Fatalf("saves = %d, targets = %v; want one save filed into %s", fake.saveItems, fake.targets, want)
	}
	raw, err := os.ReadFile(filepath.Join(helpersTestJournalDir(t), mutation.JournalFileName))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	for line := range strings.Lines(string(raw)) {
		var entry mutation.JournalEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode journal line %s: %v", line, err)
		}
		run.journal = append(run.journal, entry)
	}
	return run
}

// namesFilingCollection reports whether v carries the requested membership.
func namesFilingCollection(t *testing.T, v any) bool {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), filingFailureCollection)
}

// filingMirrorState returns the created item's mirrored row and pending marker.
func filingMirrorState(t *testing.T, key string) (row, marker string) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	raw, err := db.Get("items", key)
	if err != nil {
		t.Fatalf("created item %s is not in the mirror: %v", key, err)
	}
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("read pending writes: %v", err)
	}
	return string(raw), string(pending[key].Changes)
}

// Zotero saved the item but refused the filing. The run is incomplete, the item
// stays applied and undoable, and nothing zotio stores claims the membership.
func TestConnectorFilingFailureIsIncompleteEverywhere(t *testing.T) {
	move := moveCommand("SAVEDKEY")
	for _, tc := range []struct {
		command, key, advice string
		mirrored             bool
	}{
		{command: "items new", key: "SAVEDKEY", advice: move, mirrored: true},
		{command: "items create", key: "SAVEDKEY", advice: move, mirrored: true},
		{command: "import doi", key: "SAVEDKEY", advice: move, mirrored: true},
		{command: "import doi --fetch-pdf", key: "SAVEDKEY", advice: move, mirrored: true},
		{command: "import url", key: "SAVEDKEY", advice: move, mirrored: true},
		{command: "import apply --fetch-pdf", key: "SAVEDKEY", advice: move},
		// The fake's key is no Zotero key, so items move would refuse it.
		{command: "import file", key: "IMPORTED", advice: "find them by title in Zotero"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			run := runWithDesktopFiling(t, tc.command, func(f *localZoteroFake, _ *rootFlags) { f.updateFails = true })
			if ExitCode(run.err) != 13 {
				t.Fatalf("err = %v (exit %d), want exit 13", run.err, ExitCode(run.err))
			}
			if run.env.OK || run.env.Result == nil || run.env.Result.Summary.Applied != 1 || run.env.Result.Summary.Failed != 0 {
				t.Fatalf("ok = %v, result = %+v; want ok:false with the create applied", run.env.OK, run.env.Result)
			}
			item := run.env.Result.Items[0]
			reason, _ := item.Reason.(map[string]any)
			if item.Status != "applied" || item.Key != tc.key || reason["filing_failed"] != true || reason["target"] != "C1" ||
				!strings.Contains(reason["filing_error"].(string), "updateSession") {
				t.Fatalf("item = %+v, want the applied key and the filing failure", item)
			}
			if namesFilingCollection(t, item.Item) {
				t.Fatalf("post-write item claims the collection: %v", item.Item)
			}
			for _, want := range []string{"do not create them again", tc.advice} {
				if len(run.env.Warnings) == 0 || !strings.Contains(run.env.Warnings[0], want) || !strings.Contains(run.stderr, want) {
					t.Fatalf("warnings = %q, stderr = %q; want both to say %q", run.env.Warnings, run.stderr, want)
				}
			}

			final := run.journal[len(run.journal)-1]
			if final.Partial || final.OK || len(run.journal) < 2 {
				t.Fatalf("journal = %+v, want checkpoints and a final record with ok:false", run.journal)
			}
			for _, entry := range run.journal {
				op := entry.Ops[0]
				if op.Kind == "attachment_create" {
					continue // the checkpoint of a resolver PDF
				}
				if op.Key != tc.key || op.Status != "applied" || len(op.Changes) == 0 || namesFilingCollection(t, op.Changes) {
					t.Fatalf("journaled op = %+v, want the applied key without the collection", op)
				}
				if evidence, _ := op.Reason.(map[string]any); evidence["session"] != reason["session"] || evidence["session"] == "" {
					t.Fatalf("journaled reason = %v, want the save session", op.Reason)
				}
			}
			inverse, refused := mutation.InverseOps(final)
			if len(refused) != 0 || len(inverse) != 1 || inverse[0].Key != tc.key || inverse[0].Kind != "undo.item_create" {
				t.Fatalf("undo = %+v, refused = %+v; want the created item trashed", inverse, refused)
			}

			if tc.mirrored {
				row, marker := filingMirrorState(t, tc.key)
				if !strings.Contains(row, "Filed Paper") || strings.Contains(row, "collections") || strings.Contains(marker, filingFailureCollection) {
					t.Fatalf("mirror row = %s, marker = %s; want the item with no membership", row, marker)
				}
			}
		})
	}
}

// A stored create has no file yet and a recognized PDF no confirmed outcome, so
// these stay committed conflicts. The run still exits 13 for the filing, and
// the replay guard still refuses a second save.
func TestConnectorFilingFailureOfCommittedConflicts(t *testing.T) {
	for _, tc := range []struct {
		command, message string
		advice           []string
	}{
		{command: "import apply stored", message: "its file was not attached",
			advice: []string{"find them by title in Zotero", "their files are not attached"}},
		{command: "import apply recognize", message: "file the saved item", advice: []string{moveCommand("SAVEDKEY")}},
		{command: "import pdf", message: "file the saved item", advice: []string{moveCommand("SAVEDKEY")}},
	} {
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s unknown=%v", tc.command, unknown), func(t *testing.T) {
				run := runWithDesktopFiling(t, tc.command, func(f *localZoteroFake, _ *rootFlags) {
					f.updateFails = true
					if unknown {
						answerFiling(http.StatusInternalServerError, strings.NewReader("boom"))
					}
				})
				if ExitCode(run.err) != 13 || run.env.OK || run.env.Result.Summary.Conflicts != 1 || run.env.Result.Summary.Applied != 0 {
					t.Fatalf("err = %v (exit %d), result = %+v; want exit 13 and one conflict", run.err, ExitCode(run.err), run.env.Result)
				}
				reason, _ := run.env.Result.Items[0].Reason.(map[string]any)
				message, _ := reason["message"].(string)
				if reason["filing_failed"] != true || reason["committed"] != true || reason["target"] != "C1" ||
					reason["collection"] != filingFailureCollection || reason["outcome"] != nil || !strings.Contains(message, tc.message) ||
					strings.Contains(message, "upload did not finish") || strings.Contains(message, "may have saved") {
					t.Fatalf("reason = %v, want the filing failure of a saved item", reason)
				}
				want := append([]string{"created 1 item(s)", "do not create them again"}, tc.advice...)
				if (reason["filing_outcome"] == "unknown") != unknown {
					t.Fatalf("filing_outcome = %v, want unknown = %v", reason["filing_outcome"], unknown)
				}
				if unknown {
					want = append(want, "could not confirm that it filed them", "check their collections first")
				}
				for _, text := range want {
					if len(run.env.Warnings) == 0 || !strings.Contains(run.env.Warnings[0], text) || !strings.Contains(run.err.Error(), text) {
						t.Fatalf("warnings = %q, err = %v; want both to say %q", run.env.Warnings, run.err, text)
					}
				}
				for _, entry := range run.journal {
					evidence, _ := entry.Ops[0].Reason.(map[string]any)
					if entry.OK || entry.Ops[0].Status != "conflict" || evidence["filing_failed"] != true || evidence["session"] != reason["session"] {
						t.Fatalf("journal = %+v, want the conflict with its filing evidence", entry)
					}
				}
				if saves, err := run.rerun(); err == nil || saves != 1 {
					t.Fatalf("rerun: saves = %d, err = %v; want a refusal before a second save", saves, err)
				}
			})
		}
	}
}

// A 5xx or a lost reply does not prove that the item is unfiled.
func TestConnectorFilingOutcomeUnknown(t *testing.T) {
	for _, command := range []string{"items new", "items create", "import doi", "import apply --fetch-pdf", "import file"} {
		t.Run(command, func(t *testing.T) {
			run := runWithDesktopFiling(t, command, func(*localZoteroFake, *rootFlags) {
				answerFiling(http.StatusInternalServerError, strings.NewReader("boom"))
			})
			reason, _ := run.env.Result.Items[0].Reason.(map[string]any)
			message, _ := reason["message"].(string)
			if ExitCode(run.err) != 13 || run.env.OK || reason["filing_outcome"] != "unknown" || !strings.Contains(message, "could not be confirmed") ||
				!strings.Contains(run.err.Error(), "could not") || strings.Contains(run.err.Error(), "filing failed") {
				t.Fatalf("err = %v, reason = %v; want an unconfirmed filing", run.err, reason)
			}
			if len(run.env.Warnings) == 0 || !strings.Contains(run.env.Warnings[0], "could not confirm that it filed them") || !strings.Contains(run.env.Warnings[0], "check their collections first") {
				t.Fatalf("warnings = %q, want advice to check first", run.env.Warnings)
			}
			for _, entry := range run.journal {
				if namesFilingCollection(t, entry.Ops[0].Changes) {
					t.Fatalf("journaled op = %+v, want no unproven membership", entry.Ops[0])
				}
			}
		})
	}
}

// The translator can create items without telling zotio their keys. They stay
// conflicts, and the filing report counts them.
func TestImportFileFilingFailureCountsKeylessRecords(t *testing.T) {
	for _, tc := range []struct {
		name               string
		keys               []string
		collection         string
		applied, conflicts int
		advice             string
	}{
		{name: "all keyless", keys: []string{"", ""}, collection: filingFailureCollection, conflicts: 2, advice: "find them by title"},
		{name: "one keyless", keys: []string{"KEEPSIT2", ""}, collection: filingFailureCollection, applied: 1, conflicts: 1, advice: "find them by title"},
		{name: "all keyed", keys: []string{"KEEPSIT2", "DRAPSIT2"}, collection: filingFailureCollection, applied: 2, advice: moveCommand("KEEPSIT2", "DRAPSIT2")},
		{name: "key with shell syntax", keys: []string{"KEEPSIT2", "$(id)"}, collection: filingFailureCollection, applied: 2, advice: "find them by title"},
		{name: "invalid collection", keys: []string{"KEEPSIT2", "DRAPSIT2"}, collection: "$(id)", applied: 2, advice: "in Zotero (keys KEEPSIT2, DRAPSIT2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importfileJournal(t)
			flags := &rootFlags{yes: true, maxChanges: -1, configPath: testConfigFile(t, "http://127.0.0.1:1/api/users/0")}
			session := &importFileConnectorSession{
				flags: flags, records: 3, imported: 2, sessionID: "s1", keys: tc.keys, target: "C1", collectionKey: tc.collection,
				done: true, err: errors.New("refused"),
			}
			ops := make([]mutation.Op, 3) // the translator left the third record out
			for i := range ops {
				ops[i] = mutation.Op{ID: fmt.Sprint(i), Kind: "item_create", Changes: []mutation.Change{{Field: "item", Add: "record"}},
					Apply: func() (string, any, error) { return session.apply(nil, i) }}
			}
			env, err := runMutation(t.Context(), flags, "import.file", ops, func(o *mutation.Options) { o.ContinueOnError = true })
			sum := env.Result.Summary
			if ExitCode(err) != 13 || env.OK || sum.Applied != tc.applied || sum.Conflicts != tc.conflicts || sum.Skipped != 1 {
				t.Fatalf("err = %v (exit %d), summary = %+v; want exit 13", err, ExitCode(err), sum)
			}
			if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "created 2 item(s)") || !strings.Contains(env.Warnings[0], tc.advice) || strings.Contains(env.Warnings[0], "$(id)") {
				t.Fatalf("warnings = %q, want one for both items that says %q", env.Warnings, tc.advice)
			}
			entries, listErr := mutation.ListEntries(helpersTestJournalDir(t))
			if listErr != nil || len(entries) != 1 {
				t.Fatalf("journal = %+v, err = %v; want one run", entries, listErr)
			}
			for _, op := range entries[0].Ops[:2] {
				if evidence, _ := op.Reason.(map[string]any); evidence["filing_error"] != "refused" {
					t.Fatalf("journaled op = %+v, want the filing error", op)
				}
			}
		})
	}
}

// --collection-name files through the Web API after the save. Its failure is
// the same incomplete run as a refused save session.
func TestImportPDFCollectionNameFilingFailure(t *testing.T) {
	f := newFakeImportPDFAPI(t)
	f.recognizedTitle, f.recognizedType = "Named Paper", "journalArticle"
	f.topItems = []map[string]any{{"key": "KEEPSIT2", "data": map[string]any{"key": "KEEPSIT2", "itemType": "journalArticle",
		"title": f.recognizedTitle, "dateAdded": time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)}}}
	f.collections["Existing"] = filingFailureCollection
	f.itemVersion["KEEPSIT2"] = 0 // no version, so the membership PATCH is refused before it is sent
	path := writeImportPDFFixture(t, t.TempDir(), "named.pdf")
	flags := f.flags(t)
	flags.yes = true
	op := importPDFOpWithOptions(testApplyCmd(), flags, f.conn(), path, filepath.Base(path), 1, importPDFOptions{Collection: "Existing", OnDuplicate: "create"})
	env, err := runMutation(t.Context(), flags, "import.pdf", []mutation.Op{op})
	if ExitCode(err) != 13 || env.OK || env.Result.Summary.Conflicts != 1 || len(f.patchedItems) != 0 {
		t.Fatalf("err = %v (exit %d), result = %+v; want exit 13 and one conflict", err, ExitCode(err), env.Result)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], `into target "Existing"`) || !strings.Contains(env.Warnings[0], moveCommand("KEEPSIT2")) {
		t.Fatalf("warnings = %q, want the recovery command", env.Warnings)
	}
}

// An accepted filing keeps the membership in the journal and the mirror, also
// when only the body of the desktop's success reply is lost.
func TestConnectorFilingSuccessKeepsMembership(t *testing.T) {
	for _, command := range []string{"items new", "items create", "import doi", "items new, reply cut", "items create, reply cut", "import doi, reply cut"} {
		t.Run(command, func(t *testing.T) {
			command, cut := strings.CutSuffix(command, ", reply cut")
			run := runWithDesktopFiling(t, command, func(*localZoteroFake, *rootFlags) {
				if cut {
					answerFiling(http.StatusOK, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
			})
			if run.err != nil || !run.env.OK || len(run.env.Warnings) != 0 {
				t.Fatalf("err = %v, ok = %v, warnings = %v; want a clean success", run.err, run.env.OK, run.env.Warnings)
			}
			for _, entry := range run.journal {
				if !namesFilingCollection(t, entry.Ops[0].Changes) || entry.Ops[0].Reason != nil {
					t.Fatalf("journaled op = %+v, want the filed item", entry.Ops[0])
				}
			}
			if row, _ := filingMirrorState(t, "SAVEDKEY"); !strings.Contains(row, filingFailureCollection) {
				t.Fatalf("mirror row = %s, want the membership", row)
			}
		})
	}
}

// An explicit --connector-target outranks the item's own collections. zotio
// records the one the target provably stands for, and no other.
func TestConnectorTargetOverrideRecordsOnlyTheFiledCollection(t *testing.T) {
	collections := func(status int, rows ...string) func() {
		return func() {
			next := http.DefaultTransport
			http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/users/0/collections" {
					return next.RoundTrip(r)
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Request: r,
					Body: io.NopCloser(strings.NewReader("[" + strings.Join(rows, ",") + "]"))}, nil
			})
		}
	}
	for _, tc := range []struct {
		name, target string
		serve        func()
		filed        bool
	}{
		{name: "same collection", target: "C1", filed: true},
		{name: "other collection", target: "C2"},
		{name: "library root", target: "L1"},
		{name: "collections unreadable", target: "C1", serve: collections(http.StatusForbidden)},
		{name: "two collections of that path", target: "C1", serve: collections(http.StatusOK,
			apiCollectionRowJSON("ABCD2345", "Team", ""), apiCollectionRowJSON("EFGH2345", "Team", ""))},
	} {
		for _, command := range []string{"items new", "items create", "import doi", "import url"} {
			t.Run(tc.name+"/"+command, func(t *testing.T) {
				run := runWithDesktopFiling(t, command, func(_ *localZoteroFake, flags *rootFlags) {
					flags.connectorTarget = tc.target
					if tc.serve != nil {
						tc.serve()
					}
				})
				if run.err != nil || !run.env.OK || run.env.Result.Items[0].Key != "SAVEDKEY" {
					t.Fatalf("err = %v, env = %+v; want a clean create", run.err, run.env.Result)
				}
				if got := namesFilingCollection(t, run.env.Result.Items[0].Item); got != tc.filed {
					t.Fatalf("post-write item names the collection = %v, want %v", got, tc.filed)
				}
				for _, entry := range run.journal {
					if got := namesFilingCollection(t, entry.Ops[0].Changes); got != tc.filed || entry.Ops[0].Key != "SAVEDKEY" {
						t.Fatalf("journaled op = %+v, want membership %v", entry.Ops[0], tc.filed)
					}
				}
				row, marker := filingMirrorState(t, "SAVEDKEY")
				if strings.Contains(row, filingFailureCollection) != tc.filed || strings.Contains(marker, filingFailureCollection) != tc.filed {
					t.Fatalf("mirror row = %s, marker = %s; want membership %v", row, marker, tc.filed)
				}
				if !tc.filed && strings.Contains(row, `"collections"`) {
					t.Fatalf("mirror row = %s; want no claim about collections", row)
				}
			})
		}
	}
}

// One session files every item into one target, so each item keeps at most that
// collection, and none when an unconfirmed save stopped the run before filing.
func TestItemsCreateTargetOverrideAppliesPerItem(t *testing.T) {
	created := []itemsCreateFixtureItem{{key: "KEEPSIT2", title: "One"}, {key: "DRAPSIT2", title: "Two"}, {key: "BARESIT2", title: "Three"}}
	const items = `[{"itemType":"journalArticle","title":"One","collections":["EFGH2345","ABCD2345"]},` +
		`{"itemType":"journalArticle","title":"Two","collections":["EFGH2345"]},{"itemType":"journalArticle","title":"Three"}]`
	for _, tc := range []struct {
		name       string
		surfaced   int
		saveStatus int
		want       []any
	}{
		{name: "filed", surfaced: 3, want: []any{"ABCD2345"}},
		{name: "recovered and filed", surfaced: 3, saveStatus: http.StatusInternalServerError, want: []any{"ABCD2345"}},
		{name: "stopped before filing", surfaced: 1, saveStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateItemsCreateConnectorEnv(t)
			importfileJournal(t)
			fixture := newItemsCreateConnectorFixture(t, created[:tc.surfaced], 0)
			fixture.saveStatus = tc.saveStatus
			desktop := http.DefaultTransport
			http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/users/0/collections" {
					return desktop.RoundTrip(r)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(
					"[" + apiCollectionRowJSON("ABCD2345", "Filed", "") + "," + apiCollectionRowJSON("EFGH2345", "Other", "") + "]"))}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = desktop })
			flags := &rootFlags{asJSON: true, yes: true, via: "connector", connectorTarget: "C1234567", maxChanges: -1,
				timeout: 5 * time.Second, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
			if _, err := runItemsCreate(t, flags, "--items", items); (err == nil) != (tc.want != nil) {
				t.Fatalf("items create: %v", err)
			}
			entries, err := mutation.ListEntries(helpersTestJournalDir(t))
			if err != nil || len(entries) != 1 {
				t.Fatalf("journal = %+v, err = %v; want one run", entries, err)
			}
			for i, op := range entries[0].Ops {
				if op.Status != "applied" {
					continue
				}
				body, _ := op.Changes[0].Add.(map[string]any)
				var want any
				if i == 0 && tc.want != nil {
					want = tc.want
				}
				if op.Key != created[i].key || !reflect.DeepEqual(body["collections"], want) {
					t.Fatalf("journaled op %d = %+v, want collections %v", i, op, want)
				}
			}
		})
	}
}

// With no confirmed key there is nothing to undo or to mirror by key: the
// journal keeps the save session, and only a refresh can show the item.
func TestConnectorFilingFailureWithoutKeyKeepsEvidence(t *testing.T) {
	for _, command := range []string{"items new", "items create", "import doi"} {
		t.Run(command, func(t *testing.T) {
			run := runWithDesktopFiling(t, command, func(f *localZoteroFake, _ *rootFlags) { f.updateFails, f.saveLost = true, true })
			if ExitCode(run.err) != 13 || run.env.OK || run.env.Result.Summary.Applied != 1 || run.env.Result.Items[0].Key != "" {
				t.Fatalf("err = %v, env = %+v; want exit 13 and an applied create without a key", run.err, run.env.Result)
			}
			if len(run.env.Warnings) == 0 || !strings.Contains(run.env.Warnings[0], "find them by title in Zotero") || strings.Contains(run.env.Warnings[0], "items move") {
				t.Fatalf("warnings = %q, want advice that needs no key", run.env.Warnings)
			}
			op := run.journal[len(run.journal)-1].Ops[0]
			if evidence, _ := op.Reason.(map[string]any); op.Key != "" || evidence["session"] == nil || evidence["session"] == "" || namesFilingCollection(t, op.Changes) {
				t.Fatalf("journaled op = %+v, want the session and no membership", op)
			}
			if run.itemGET == 0 {
				t.Fatal("the mirror was not refreshed for an item without a key")
			}
		})
	}
}

// A failed filing makes any other outcome partial, except the journal barrier,
// which tells the user that a landed write has no record.
func TestFailedFilingExitCodePrecedence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	create := func(id, status string, reason map[string]any, err error) mutation.Op {
		return mutation.Op{ID: id, Key: "planned", Kind: "item_create", Changes: []mutation.Change{{Field: "source", Add: "x"}},
			Apply: func() (string, any, error) { return status, reason, err }}
	}
	unfiled := create("unfiled", "applied", filingFailedReason("SAVEDKEY", "s1", "C1", "", errors.New("refused")), nil)
	conflict := create("conflict", "conflict", map[string]any{"message": "unknown"}, errors.New("no answer"))
	applied := create("applied", "applied", itemCreateAppliedReason("web", "WEBKEY22"), nil)
	for _, tc := range []struct {
		name        string
		ops         []mutation.Op
		journalDown bool
		exit        int
		notRun      int
	}{
		{name: "alone", ops: []mutation.Op{unfiled}, exit: 13},
		{name: "later items still run", ops: []mutation.Op{unfiled, applied}, exit: 13},
		{name: "with a conflict", ops: []mutation.Op{unfiled, conflict}, exit: 13},
		{name: "journal barrier", ops: []mutation.Op{unfiled, applied}, journalDown: true, exit: 9, notRun: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := mutationOutcomeRecorder
			t.Cleanup(func() { mutationOutcomeRecorder = old })
			mutationOutcomeRecorder = nil
			if tc.journalDown {
				mutationOutcomeRecorder = func(string, string, string, mutation.Op, mutation.ResultItem) error { return errors.New("disk full") }
			}
			flags := &rootFlags{yes: true, maxChanges: -1, configPath: testConfigFile(t, "http://127.0.0.1:1/api/users/0")}
			env, err := runMutation(context.Background(), flags, "items.create", tc.ops)
			if ExitCode(err) != tc.exit || env.OK || env.Result.Summary.NotAttempted != tc.notRun {
				t.Fatalf("err = %v (exit %d), ok = %v, summary = %+v; want exit %d", err, ExitCode(err), env.OK, env.Result.Summary, tc.exit)
			}
			if !strings.Contains(strings.Join(env.Warnings, "\n"), "did not file them") {
				t.Fatalf("warnings = %q, want the failed filing", env.Warnings)
			}
		})
	}
}

func TestFailedFilingScopesRecoveryAndOmitsResponseBody(t *testing.T) {
	t.Setenv("ZOTERO_GROUP", "333")
	const path = "my config.toml"
	cause := errors.New("\x1b[2J" + strings.Repeat("response", 4096))
	reason := filingFailedReason("SAVEDKEY", "s1", "C1", filingFailureCollection, cause)
	for _, n := range []int{1, failedFilingKeysShown + 1} {
		env := mutation.Envelope{Result: &mutation.Result{Items: slices.Repeat([]mutation.ResultItem{{Status: "applied", Reason: reason}}, n)}}
		err, _ := reportFailedFilings(&env, path)
		if err == nil || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "--group= --config "+shellQuotePath(path)) ||
			strings.Contains(env.Warnings[0], "--yes") || strings.ContainsAny(env.Warnings[0], "\x1b\n") || strings.Contains(env.Warnings[0], "response") {
			t.Fatalf("unexpected recovery advice: %.500q", env.Warnings)
		}
		if reason["filing_error"] != cause.Error() {
			t.Fatal("lost the filing error in the structured result")
		}
	}
}

// A shared save session gives one warning, and a long one names no keys.
func TestFailedFilingWarningsGroupBySession(t *testing.T) {
	env := mutation.Envelope{OK: true, Result: &mutation.Result{}}
	add := func(session, collection string, count int) {
		for range count {
			env.Result.Items = append(env.Result.Items, mutation.ResultItem{Key: "SAVEDKEY", Status: "applied",
				Reason: filingFailedReason("SAVEDKEY", session, "C1", collection, errors.New("refused"))})
		}
	}
	add("s1", filingFailureCollection, failedFilingKeysShown+1)
	add("s2", "", 2)
	if err, _ := reportFailedFilings(&env, ""); err == nil || env.OK || len(env.Warnings) != 2 {
		t.Fatalf("err = %v, ok = %v, warnings = %q; want one warning for each session", err, env.OK, env.Warnings)
	}
	if !strings.Contains(env.Warnings[0], "created 11 item(s)") || !strings.Contains(env.Warnings[0], "--keys-from FILE --to "+shellQuotePath(filingFailureCollection)) || strings.Contains(env.Warnings[0], "SAVEDKEY") {
		t.Fatalf("warning = %q, want the count and --keys-from without keys", env.Warnings[0])
	}
	if !strings.Contains(env.Warnings[1], "created 2 item(s)") || !strings.Contains(env.Warnings[1], "SAVEDKEY, SAVEDKEY") {
		t.Fatalf("warning = %q, want the keys", env.Warnings[1])
	}
}
