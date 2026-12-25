// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/mutation"
)

// undoBatchPlane serves the reads and writes of `journal undo` for a user
// library: single-item reads (preview and the per-item path), the batched
// list read, children reads, multi-object POSTs and per-item PATCHes.
type undoBatchPlane struct {
	t        *testing.T
	mu       sync.Mutex
	items    map[string]map[string]any // live items by key
	children map[string][]map[string]any
	stale    map[string]bool // POST objects that lose their precondition
	posts    [][]map[string]any
	patches  int
	lists    int
	failFrom int // POSTs that succeed before one is forbidden; 0 never fails
}

const undoBatchPrefix = "/users/111/items"

func (p *undoBatchPlane) row(key string) map[string]any {
	item := p.items[key]
	return map[string]any{
		"key": key, "version": item["version"],
		"data": map[string]any{"key": key, "itemType": item["itemType"], "deleted": item["deleted"], "parentItem": item["parentItem"]},
		"meta": map[string]any{"numChildren": len(p.children[key])},
	}
}

func (p *undoBatchPlane) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rest := strings.TrimPrefix(r.URL.Path, undoBatchPrefix)
	switch {
	case r.Method == http.MethodGet && rest == "":
		p.lists++
		keys := strings.Split(r.URL.Query().Get("itemKey"), ",")
		if r.URL.Query().Get("includeTrashed") != "1" || len(keys) > zoteroBatchWriteMax || r.URL.Query().Get("limit") != strconv.Itoa(len(keys)) {
			p.t.Errorf("list read %s: want includeTrashed=1 and limit = key count <= 50", r.URL.RawQuery)
		}
		rows := []map[string]any{}
		for _, key := range keys {
			if _, ok := p.items[key]; ok {
				rows = append(rows, p.row(key))
			}
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
		_ = json.NewEncoder(w).Encode(rows)
	case r.Method == http.MethodGet && strings.HasSuffix(rest, "/children"):
		kids := p.children[strings.Trim(strings.TrimSuffix(rest, "/children"), "/")]
		w.Header().Set("Total-Results", strconv.Itoa(len(kids)))
		_ = json.NewEncoder(w).Encode(kids)
	case r.Method == http.MethodGet:
		key := strings.Trim(rest, "/")
		if _, ok := p.items[key]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(p.row(key))
	case r.Method == http.MethodPost && rest == "":
		if p.failFrom > 0 && len(p.posts) >= p.failFrom {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var objects []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&objects); err != nil || len(objects) > zoteroBatchWriteMax {
			p.t.Errorf("batch write: %d object(s), decode error %v", len(objects), err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.posts = append(p.posts, objects)
		successful, failed := map[string]any{}, map[string]any{}
		for i, object := range objects {
			key, _ := object["key"].(string)
			item, ok := p.items[key]
			if !ok || p.stale[key] || object["version"] != item["version"] {
				failed[strconv.Itoa(i)] = map[string]any{"key": key, "code": 412, "message": "Item has been modified since specified version"}
				continue
			}
			item["deleted"] = object["deleted"]
			item["version"] = item["version"].(float64) + 1
			successful[strconv.Itoa(i)] = p.row(key)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"successful": successful, "unchanged": map[string]any{}, "failed": failed})
	case r.Method == http.MethodPatch:
		p.patches++
		w.WriteHeader(http.StatusNoContent)
	default:
		p.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}
}

func undoBatchKey(i int) string {
	const alphabet = "23456789ABCDEFGHIJKLMNPQRSTUVWXYZ"
	return fmt.Sprintf("BTCH%c%cZZ", alphabet[i/len(alphabet)], alphabet[i%len(alphabet)])
}

func writeUndoBatchEntry(t *testing.T, entry mutation.JournalEntry) {
	t.Helper()
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
}

// L22: undoing a 120-item import sent one guarded PATCH per item. With
// --batch the trash writes travel 50 per request while every item keeps its
// own outcome: the item the user edited since is its own conflict, the item
// with a foreign child stays live and never enters a write, and a gone item is
// a no-op.
func TestJournalUndoBatchTrashesCreatesFiftyPerRequest(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	const created = 120
	gone, foreign, edited := undoBatchKey(5), undoBatchKey(7), undoBatchKey(60)
	plane := &undoBatchPlane{t: t, items: map[string]map[string]any{}, children: map[string][]map[string]any{}, stale: map[string]bool{edited: true}}
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	entry := mutation.JournalEntry{RunID: "import120", Library: "user", Timestamp: start.Add(4 * time.Minute), StartedAt: &start}
	for i := range created {
		key := undoBatchKey(i)
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: "c" + strconv.Itoa(i), Key: key, Kind: "import_create", Status: "applied", Changes: []mutation.Change{{Field: "item", Add: "created"}}})
		if key != gone {
			plane.items[key] = map[string]any{"version": float64(40), "itemType": "book", "deleted": float64(0)}
		}
	}
	plane.children[foreign] = []map[string]any{{"key": "FRGN2345", "data": map[string]any{"itemType": "note", "dateAdded": start.Add(-time.Hour).Format(time.RFC3339)}}}
	server := httptest.NewServer(http.HandlerFunc(plane.serve))
	defer server.Close()
	writeUndoBatchEntry(t, entry)
	args := []string{"--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", entry.RunID, "--json"}

	// The preview does not depend on --batch.
	perItem, _, perItemErr := runJournalIdentityCommand(t, args...)
	batched, _, batchedErr := runJournalIdentityCommand(t, append(args, "--batch")...)
	if perItem != batched || ExitCode(perItemErr) != ExitCode(batchedErr) {
		t.Fatalf("--batch changed the preview:\nper-item (%v): %s\nbatched (%v): %s", perItemErr, perItem, batchedErr, batched)
	}
	if !strings.Contains(batched, `"foreign_children"`) || len(plane.posts) != 0 || plane.patches != 0 {
		t.Fatalf("preview should flag the foreign child and write nothing: posts=%d patches=%d out=%s", len(plane.posts), plane.patches, batched)
	}

	plane.lists = 0
	out, _, err := runJournalIdentityCommand(t, append(args, "--yes", "--batch")...)
	if ExitCode(err) != 1 {
		t.Fatalf("exit = %d (%v), want 1 for the conflicts; out=%s", ExitCode(err), err, out)
	}
	if len(plane.posts) > 3 || plane.patches != 0 || plane.lists != 3 {
		t.Fatalf("requests: %d POST, %d PATCH, %d list reads; want at most 3 POST, no PATCH, 3 list reads", len(plane.posts), plane.patches, plane.lists)
	}
	sent := map[string]bool{}
	for _, post := range plane.posts {
		for _, object := range post {
			key := object["key"].(string)
			if sent[key] || object["deleted"] != float64(1) || object["version"] != float64(40) || len(object) != 3 {
				t.Fatalf("object %v: want one {key, version 40, deleted 1} per key", object)
			}
			sent[key] = true
		}
	}
	if len(sent) != created-2 || sent[gone] || sent[foreign] {
		t.Fatalf("sent %d objects (gone sent: %t, foreign sent: %t), want %d", len(sent), sent[gone], sent[foreign], created-2)
	}
	var env mutation.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Result == nil {
		t.Fatalf("decode envelope: %v; out=%s", err, out)
	}
	if s := env.Result.Summary; s.Applied != created-3 || s.Conflicts != 2 || s.NoOp != 1 || s.Failed != 0 || s.NotAttempted != 0 {
		t.Fatalf("summary = %+v, want %d applied, 2 conflicts, 1 no-op", s, created-3)
	}
	for _, item := range env.Result.Items {
		reason, _ := item.Reason.(map[string]any)
		switch item.Key {
		case edited:
			if item.Status != "conflict" || reason["code"] != float64(412) {
				t.Fatalf("edited item = %+v, want its own 412 conflict", item)
			}
		case foreign:
			if item.Status != "conflict" || reason["code"] != "foreign_children" {
				t.Fatalf("foreign-child parent = %+v, want foreign_children conflict", item)
			}
		case gone:
			if item.Status != "no_op" || reason["code"] != "already_trashed" {
				t.Fatalf("gone item = %+v, want already_trashed no-op", item)
			}
		default:
			if item.Status != "applied" || reason["deleted"] != true {
				t.Fatalf("item %s = %+v, want applied with deleted=true", item.Key, item)
			}
			if plane.items[item.Key]["deleted"] != float64(1) {
				t.Fatalf("item %s was not trashed on the plane", item.Key)
			}
		}
	}
	if plane.items[foreign]["deleted"] != float64(0) || plane.items[edited]["deleted"] != float64(0) {
		t.Fatal("the foreign-child parent and the edited item must stay live")
	}
}

// Undoing `items delete` with --batch restores in one write, and an item that
// is no longer in the trash stays out of it.
func TestJournalUndoBatchRestoresTrashedItems(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	trashed, restored := undoBatchKey(1), undoBatchKey(2)
	plane := &undoBatchPlane{t: t, items: map[string]map[string]any{
		trashed:  {"version": float64(9), "itemType": "book", "deleted": float64(1)},
		restored: {"version": float64(9), "itemType": "book", "deleted": float64(0)},
	}, children: map[string][]map[string]any{}}
	server := httptest.NewServer(http.HandlerFunc(plane.serve))
	defer server.Close()
	entry := mutation.JournalEntry{RunID: "trash2", Library: "user", Timestamp: time.Now()}
	for _, key := range []string{trashed, restored} {
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: "t" + key, Key: key, Kind: "item_trash", Status: "applied", Changes: []mutation.Change{{Field: "deleted", Add: true}}})
	}
	writeUndoBatchEntry(t, entry)
	out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", entry.RunID, "--json", "--yes", "--batch")
	if err != nil {
		t.Fatalf("undo: %v; out=%s", err, out)
	}
	if len(plane.posts) != 1 || len(plane.posts[0]) != 1 || plane.posts[0][0]["key"] != trashed || plane.posts[0][0]["deleted"] != float64(0) || plane.posts[0][0]["version"] != float64(9) {
		t.Fatalf("posts = %v, want one {key %s, version 9, deleted 0}", plane.posts, trashed)
	}
	if !strings.Contains(out, `"already_restored"`) || plane.items[trashed]["deleted"] != float64(0) {
		t.Fatalf("want %s restored and %s an already_restored no-op: %s", trashed, restored, out)
	}
}

// --batch cannot stop at the first failure, so it refuses the flags that ask
// for that before it reads the journal or sends a request.
func TestJournalUndoBatchRefusesFailFastFlags(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("refused flags sent %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	config := testConfigFile(t, server.URL+"/users/111")
	for _, extra := range [][]string{{"--max-failures", "1"}, {"--continue-on-error=false"}} {
		_, _, err := runJournalIdentityCommand(t, append([]string{"--config", config, "journal", "undo", "anyrun", "--json", "--batch"}, extra...)...)
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--batch") {
			t.Fatalf("%v: err = %v (exit %d), want usage exit 2 naming --batch", extra, err, ExitCode(err))
		}
	}
}

// A PDF the run attached is the run's own, but annotations the user made on it
// afterwards are not. Trashing the parent would take them along, so the parent
// stays, in preview and apply, per item and batched.
func TestJournalUndoCreateKeepsParentWithForeignGrandchildren(t *testing.T) {
	const parent, attachment, annotation = "PRNT2345", "ATCH2345", "ANNT2345"
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{name: "per item"},
		{name: "batch", extra: []string{"--batch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			plane := &undoBatchPlane{
				t:     t,
				items: map[string]map[string]any{parent: {"version": float64(40), "itemType": "book", "deleted": float64(0)}},
				children: map[string][]map[string]any{
					parent:     {{"key": attachment, "data": map[string]any{"itemType": "attachment", "contentType": "application/pdf"}}},
					attachment: {{"key": annotation, "data": map[string]any{"itemType": "annotation"}}},
				},
			}
			server := httptest.NewServer(http.HandlerFunc(plane.serve))
			defer server.Close()
			writeUndoBatchEntry(t, mutation.JournalEntry{
				RunID: "import1", Library: "user", Timestamp: time.Now(),
				Ops: []mutation.JournalOp{{ID: "c", Key: parent, Kind: "import_create", Status: "applied", CreatedChild: attachment, Changes: []mutation.Change{{Field: "item", Add: "created"}}}},
			})
			args := append([]string{"--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "import1", "--json"}, tc.extra...)
			for _, mode := range [][]string{nil, {"--yes"}} {
				out, _, err := runJournalIdentityCommand(t, append(args, mode...)...)
				if ExitCode(err) != 1 || !strings.Contains(out, `"foreign_children"`) || !strings.Contains(out, annotation) {
					t.Fatalf("undo %v = exit %d (%v), want foreign_children naming %s; out=%s", mode, ExitCode(err), err, annotation, out)
				}
			}
			if plane.patches != 0 || len(plane.posts) != 0 {
				t.Fatalf("writes: %d PATCH, %d POST, want none", plane.patches, len(plane.posts))
			}
		})
	}
}

// The Web API answers /children with HTTP 400 for an attachment that cannot
// carry annotations, so undo must not ask.
func TestJournalUndoTrashesParentOfLinkedURL(t *testing.T) {
	const parent, link = "PRNT2345", "LNKK2345"
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	plane := &undoBatchPlane{
		t:     t,
		items: map[string]map[string]any{parent: {"version": float64(40), "itemType": "book", "deleted": float64(0)}},
		children: map[string][]map[string]any{
			parent: {{"key": link, "data": map[string]any{"itemType": "attachment", "linkMode": "linked_url", "contentType": "text/html"}}},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+link+"/children") {
			http.Error(w, "/children can only be called on PDF, EPUB, and snapshot attachments", http.StatusBadRequest)
			return
		}
		plane.serve(w, r)
	}))
	defer server.Close()
	writeUndoBatchEntry(t, mutation.JournalEntry{
		RunID: "import1", Library: "user", Timestamp: time.Now(),
		Ops: []mutation.JournalOp{{ID: "c", Key: parent, Kind: "import_create", Status: "applied", CreatedChild: link, Changes: []mutation.Change{{Field: "item", Add: "created"}}}},
	})
	out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "import1", "--json", "--yes")
	if err != nil || plane.patches != 1 {
		t.Fatalf("undo = %v with %d patches, want the parent trashed; out=%s", err, plane.patches, out)
	}
}

// An import that created the parent and then failed to attach the file still
// created the parent under a known key, so undo trashes it. A child stays
// blocking unless the run's upload of it is confirmed.
func TestJournalUndoTrashesCommittedCreateOfFailedOp(t *testing.T) {
	const parent, attachment = "PRNT2345", "ATCH2345"
	for _, tc := range []struct {
		name    string
		child   bool
		detail  map[string]any
		blocked bool
	}{
		{name: "linked file rejected"},
		{name: "upload confirmed", child: true, detail: map[string]any{"attachment_key": attachment, "attachment_result": map[string]any{"upload": storedUploadUploaded}}},
		{name: "registration uncertain", child: true, blocked: true, detail: map[string]any{"attachment_key": attachment, "attachment_result": map[string]any{"registered": "unknown"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			plane := &undoBatchPlane{t: t, items: map[string]map[string]any{parent: {"version": float64(40), "itemType": "book", "deleted": float64(0)}}, children: map[string][]map[string]any{}}
			if tc.child {
				plane.children[parent] = []map[string]any{{"key": attachment, "data": map[string]any{"itemType": "attachment", "contentType": "application/pdf"}, "meta": map[string]any{"numChildren": 0}}}
			}
			server := httptest.NewServer(http.HandlerFunc(plane.serve))
			defer server.Close()
			reason := map[string]any{"committed": true, "key": parent, "message": "attachment failed"}
			for k, v := range tc.detail {
				reason[k] = v
			}
			writeUndoBatchEntry(t, mutation.JournalEntry{
				RunID: "import1", Library: "user", Timestamp: time.Now(),
				Ops: []mutation.JournalOp{{ID: "c", Key: parent, Kind: "import_create", Status: "failed", Reason: reason, Changes: []mutation.Change{{Field: "item", Add: "created"}}}},
			})
			out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "import1", "--json", "--yes")
			want := 1
			if tc.blocked {
				want = 0
				if ExitCode(err) != 1 || !strings.Contains(out, `"foreign_children"`) {
					t.Fatalf("undo = %v, want foreign_children; out=%s", err, out)
				}
			} else if err != nil {
				t.Fatalf("undo: %v; out=%s", err, out)
			}
			if plane.patches != want {
				t.Fatalf("patches = %d, want %d; out=%s", plane.patches, want, out)
			}
		})
	}
}

// Trashing an item that is already in the trash is nothing to do.
func TestJournalUndoLeavesAlreadyTrashedItemAlone(t *testing.T) {
	const key = "PRNT2345"
	for _, kind := range []string{"item_create", "item_restore"} {
		for _, extra := range [][]string{nil, {"--batch"}} {
			t.Run(kind+strings.Join(extra, ""), func(t *testing.T) {
				setMutationCLIEndpoint(t, "")
				installJournalIdentityRecorders(t)
				plane := &undoBatchPlane{
					t:     t,
					items: map[string]map[string]any{key: {"version": float64(40), "itemType": "book", "deleted": float64(1)}},
					// The children of a trashed item are not the run's to judge.
					children: map[string][]map[string]any{key: {{"key": "NOTE2345", "data": map[string]any{"itemType": "note"}}}},
				}
				server := httptest.NewServer(http.HandlerFunc(plane.serve))
				defer server.Close()
				writeUndoBatchEntry(t, mutation.JournalEntry{
					RunID: "run1", Library: "user", Timestamp: time.Now(),
					Ops: []mutation.JournalOp{{ID: "c", Key: key, Kind: kind, Status: "applied", Changes: []mutation.Change{{Field: "item", Add: "x"}}}},
				})
				out, _, err := runJournalIdentityCommand(t, append([]string{"--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "run1", "--json", "--yes"}, extra...)...)
				var env mutation.Envelope
				if err != nil || json.Unmarshal([]byte(out), &env) != nil || env.Result == nil || len(env.Result.Items) != 1 {
					t.Fatalf("undo: %v; out=%s", err, out)
				}
				reason, _ := env.Result.Items[0].Reason.(map[string]any)
				if env.Result.Items[0].Status != "no_op" || reason["code"] != "already_trashed" || plane.patches != 0 || len(plane.posts) != 0 {
					t.Fatalf("item = %+v, %d PATCH, %d POST; want already_trashed no-op without a write", env.Result.Items[0], plane.patches, len(plane.posts))
				}
			})
		}
	}
}

// A connector create reaches the Web API only after Zotero syncs. Until then
// the write plane answers 404 for an item that is live on this machine, and
// undo must not report it as gone. A Web create that is absent there is gone,
// whatever a stale mirror row says.
func TestJournalUndoTellsUnsyncedCreateFromGone(t *testing.T) {
	const key, synced = "PRNT2345", "SYNC2345"
	for _, tc := range []struct {
		name, via string
		args      []string
		exit      int
		patches   int
		want, not string
	}{
		{"connector preview", "connector", nil, 1, 0, `"not_on_write_plane"`, "already_trashed"},
		// Undoing only the synced item would close the run to a later undo.
		{"connector apply", "connector", []string{"--yes"}, 1, 0, "nothing was undone", "already_trashed"},
		{"connector batch", "connector", []string{"--yes", "--batch"}, 1, 0, "nothing was undone", "already_trashed"},
		{"connector continue", "connector", []string{"--yes", "--continue-on-error"}, 1, 1, `"not_on_write_plane"`, "already_trashed"},
		{"connector without a mirror", "connector no mirror", []string{"--yes"}, 1, 0, "nothing was undone", "already_trashed"},
		{"web preview", "web", nil, 0, 0, `"ok"`, "not_on_write_plane"},
		{"web apply", "web", []string{"--yes"}, 0, 1, "already_trashed", "not_on_write_plane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			mirrorWriteThrough = applyMirrorWriteThrough
			t.Cleanup(func() { mirrorWriteThrough = nil })
			plane := &undoBatchPlane{t: t, items: map[string]map[string]any{
				synced: {"version": float64(40), "itemType": "note", "deleted": float64(0)},
			}, children: map[string][]map[string]any{}}
			server := httptest.NewServer(http.HandlerFunc(plane.serve))
			defer server.Close()
			via, _, noMirror := strings.Cut(tc.via, " ")
			if !noMirror {
				itemsUpdateSeedMirrorRow(t, helpersTestDefaultDBPath(t, "zotio"), `{"key":"`+key+`","version":1,"data":{"key":"`+key+`","itemType":"book"}}`)
			}
			create := func(key string) mutation.JournalOp {
				return mutation.JournalOp{ID: key, Key: key, Kind: "item_create", Status: "applied", Reason: map[string]any{"via": via, "key": key}, Changes: []mutation.Change{{Field: "item", Add: "created"}}}
			}
			writeUndoBatchEntry(t, mutation.JournalEntry{RunID: "create1", Library: "user", Timestamp: time.Now(), Ops: []mutation.JournalOp{create(synced), create(key)}})
			args := append([]string{"--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "create1", "--json"}, tc.args...)
			out, stderr, err := runJournalIdentityCommand(t, args...)
			exit := 0
			if err != nil {
				exit = ExitCode(err)
				out += err.Error()
			}
			if exit != tc.exit || !strings.Contains(out, tc.want) || strings.Contains(out, tc.not) {
				t.Fatalf("undo = exit %d (%v), want exit %d with %s and without %s; out=%s stderr=%s", exit, err, tc.exit, tc.want, tc.not, out, stderr)
			}
			if plane.patches != tc.patches || len(plane.posts) != 0 {
				t.Fatalf("writes: %d PATCH, %d POST, want %d PATCH", plane.patches, len(plane.posts), tc.patches)
			}
		})
	}
}

// An item erased since the run has nothing to undo. Reporting it as a failure
// stopped the undo after its first write, which closed the run to a later one.
func TestJournalUndoOfTagsPassesAnErasedItem(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	var patched []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, undoBatchPrefix+"/")
		switch {
		case key == "GONE2345":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPatch:
			patched = append(patched, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = w.Write([]byte(`{"key":"` + key + `","version":5,"data":{"key":"` + key + `","version":5,"itemType":"book","tags":[{"tag":"x"}],"collections":[]}}`))
		}
	}))
	defer server.Close()
	entry := mutation.JournalEntry{RunID: "tagged1", Library: "user", Timestamp: time.Now()}
	for _, key := range []string{"AAAA2345", "GONE2345", "CCCC2345"} {
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: key, Key: key, Kind: "tag_add", Status: "applied", Changes: []mutation.Change{{Field: "tags", Add: "x"}}})
	}
	writeUndoBatchEntry(t, entry)
	out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "tagged1", "--yes", "--json")
	if err != nil || !strings.Contains(out, "item_gone") {
		t.Fatalf("undo = %v, want item_gone for the erased item; out=%s", err, out)
	}
	if len(patched) != 2 {
		t.Fatalf("patched %v, want both remaining items", patched)
	}
}

func TestJournalUndoBatchPartlyAppliedExits13(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	plane := &undoBatchPlane{t: t, items: map[string]map[string]any{}, children: map[string][]map[string]any{}, failFrom: 1}
	server := httptest.NewServer(http.HandlerFunc(plane.serve))
	defer server.Close()
	entry := mutation.JournalEntry{RunID: "create51", Library: "user", Timestamp: time.Now()}
	for i := range zoteroBatchWriteMax + 1 {
		key := batchTestKey(i)
		plane.items[key] = map[string]any{"version": float64(40), "itemType": "note", "deleted": float64(0)}
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: key, Key: key, Kind: "item_create", Status: "applied", Reason: map[string]any{"via": "web", "key": key}, Changes: []mutation.Change{{Field: "item", Add: "created"}}})
	}
	writeUndoBatchEntry(t, entry)
	out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "create51", "--yes", "--batch", "--json")
	if err == nil || ExitCode(err) != 13 || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("undo = %v (exit %d), want exit 13 that names HTTP 403; out=%s", err, ExitCode(err), out)
	}
}
