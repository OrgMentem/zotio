// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The mirror must not outlive the objects it mirrors.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

func reapTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return db, dbPath
}

func mirroredItemKeys(t *testing.T, db *store.Store, resource string) map[string]bool {
	t.Helper()
	ids, err := db.ResourceIDs(resource)
	if err != nil {
		t.Fatalf("ResourceIDs(%s): %v", resource, err)
	}
	return ids
}

// Walk-test X-4: three items the reporter permanently deleted THROUGH zotio kept
// their mirror rows, so `items list --data-source local` and `search` served
// items that return 404 on both planes, and every mirror-derived count drifted
// upward (933 top-level items against 929 real ones).
func TestPermanentDeleteReapsMirrorRow(t *testing.T) {
	db, _ := reapTestStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"GONE","version":1,"data":{"key":"GONE","itemType":"journalArticle","title":"Deleted"}}`),
		json.RawMessage(`{"key":"KEEP","version":1,"data":{"key":"KEEP","itemType":"journalArticle","title":"Kept"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	// It was also in the trash, as a permanently deleted item often is.
	if _, err := db.UpsertKeyed("items-trash", []string{"GONE"},
		[]json.RawMessage{json.RawMessage(`{"key":"GONE","data":{"key":"GONE"}}`)}); err != nil {
		t.Fatalf("seed trash mirror: %v", err)
	}

	reapMirroredItem(db, "GONE")

	items := mirroredItemKeys(t, db, "items")
	if items["GONE"] {
		t.Error("permanently deleted item still mirrored; offline reads would keep serving it")
	}
	if !items["KEEP"] {
		t.Error("reaped an unrelated item")
	}
	if mirroredItemKeys(t, db, "items-trash")["GONE"] {
		t.Error("permanently deleted item still in the trash mirror")
	}
}

// Walk-test X-3: `items trash` could not show what `items delete` had just
// trashed, because the write lands on api.zotero.org while reads go to the local
// desktop API, which does not report the trash for ~15s.
func TestTrashWriteThroughMirrorsTheItem(t *testing.T) {
	db, _ := reapTestStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"TRASHED","version":1,"data":{"key":"TRASHED","itemType":"book","title":"Just trashed"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}

	mirrorTrashedItem(db, localQueryStore{db}, "TRASHED")

	if !mirroredItemKeys(t, db, "items-trash")["TRASHED"] {
		t.Fatal("trash write-through did not record the item, so `items trash` stays blind for ~15s after `items delete`")
	}

	// Restoring it must take it back out, or the trash listing keeps a ghost.
	if err := db.ReapResource("items-trash", "TRASHED"); err != nil {
		t.Fatalf("ReapResource: %v", err)
	}
	if mirroredItemKeys(t, db, "items-trash")["TRASHED"] {
		t.Error("restore did not clear the trash mirror row")
	}
}

// A full pass is the only way zotio can learn an object is gone, because the
// local desktop API implements no /deleted feed. Anything the pass did not
// report no longer exists.
func TestSweepMissingReapsAbsentRows(t *testing.T) {
	db, _ := reapTestStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"ALIVE","version":1,"data":{"key":"ALIVE","itemType":"book"}}`),
		json.RawMessage(`{"key":"PHANTOM1","version":1,"data":{"key":"PHANTOM1","itemType":"book"}}`),
		json.RawMessage(`{"key":"PHANTOM2","version":1,"data":{"key":"PHANTOM2","itemType":"book"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}

	reaped, err := db.SweepMissing("items", map[string]bool{"ALIVE": true})
	if err != nil {
		t.Fatalf("SweepMissing: %v", err)
	}
	if reaped != 2 {
		t.Fatalf("reaped %d rows, want 2", reaped)
	}
	keys := mirroredItemKeys(t, db, "items")
	if !keys["ALIVE"] || keys["PHANTOM1"] || keys["PHANTOM2"] {
		t.Fatalf("sweep left the wrong rows: %v", keys)
	}
}

// SweepMissing itself intentionally treats an empty seen-set as "everything is
// gone" — a resource with nothing reported really did lose every row it had.
// The safety property belongs to the CALLER: syncResource only calls this after
// completedNaturally is true, which is guaranteed false for any request or
// decode error (each returns before reaching the sweep). A fetch failure can
// therefore never masquerade as "the resource is empty" and reach here with a
// stale seen-set — that guarantee, not a check on len(seenKeys), is what makes
// this safe to call unconditionally on a genuinely empty full pass (see N4-3:
// requiring seenKeys to be non-empty left a phantom items-trash row unreapable
// forever, because the live trash really was empty on every pass).
func TestSweepMissingTreatsEmptySeenSetAsEverythingGone(t *testing.T) {
	db, _ := reapTestStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"ALIVE","version":1,"data":{"key":"ALIVE","itemType":"book"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	reaped, err := db.SweepMissing("items", map[string]bool{})
	if err != nil {
		t.Fatalf("SweepMissing: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("SweepMissing reaped %d, want 1: an empty seen-set must mean everything reported is gone", reaped)
	}
}

// Write-through must dispatch on op kind, not just replay field changes.
func TestWriteThroughDispatchesTrashAndDelete(t *testing.T) {
	db, dbPath := reapTestStore(t)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"T1","version":1,"data":{"key":"T1","itemType":"book"}}`),
		json.RawMessage(`{"key":"D1","version":1,"data":{"key":"D1","itemType":"book"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	env := mutation.Envelope{
		Plan: mutation.Plan{Operations: []mutation.Op{
			{ID: "items.delete:T1", Key: "T1", Kind: "item_trash"},
			{ID: "items.delete:D1", Key: "D1", Kind: "item_delete"},
		}},
		Result: &mutation.Result{
			Summary: mutation.ResultSummary{Applied: 2},
			Items: []mutation.ResultItem{
				{OpID: "items.delete:T1", Key: "T1", Status: "applied"},
				{OpID: "items.delete:D1", Key: "D1", Status: "applied"},
			},
		},
	}
	applyMirrorWriteThrough(&env)

	db2, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()
	if !mirroredItemKeys(t, db2, "items-trash")["T1"] {
		t.Error("trashed item was not mirrored into items-trash")
	}
	if mirroredItemKeys(t, db2, "items")["D1"] {
		t.Error("permanently deleted item was not reaped from the mirror")
	}
	if !mirroredItemKeys(t, db2, "items")["T1"] {
		t.Error("a trash must not remove the item row itself; only a permanent delete does")
	}
}

// zotio-ec7c129c5d58bd24. A permanent delete goes to api.zotero.org while sync
// reads Zotero's LOCAL desktop API, which is GET-only, implements no /deleted
// feed, and only learns the delete when Zotero itself syncs down. Any sync
// inside that lag window used to re-insert the purged item into `resources`,
// after which offline reads, search and every mirror-derived count served an
// item that 404s on BOTH planes until a later full pass swept it.
//
// The reap now leaves a deletion marker, and reconcilePendingWrites drops the
// listed row instead of storing it.
func TestSyncDoesNotResurrectAPermanentlyDeletedItem(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	db := syncTestOpenStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PURGED","version":1,"data":{"key":"PURGED","itemType":"book","title":"Purged"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if _, err := db.UpsertKeyed("items-trash", []string{"PURGED"},
		[]json.RawMessage{json.RawMessage(`{"key":"PURGED","version":1,"data":{"key":"PURGED","itemType":"book","title":"Purged"}}`)}); err != nil {
		t.Fatalf("seed trash mirror: %v", err)
	}

	reapMirroredItem(db, "PURGED")

	// The local desktop API still lists the deleted item on both listings,
	// exactly as it does until Zotero syncs the delete down. Only /items
	// carries the unrelated item: a trash listing that also reported it would
	// legitimately trash it through reconcileItemLifecycleTx, which is a
	// different mechanism than the one under test.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		purged := `{"key":"PURGED","version":1,"data":{"key":"PURGED","itemType":"book","title":"Purged"}}`
		if strings.HasSuffix(r.URL.Path, "/items/trash") {
			_, _ = w.Write([]byte(`[` + purged + `]`))
			return
		}
		_, _ = w.Write([]byte(`[` + purged + `,` +
			`{"key":"SURVIVOR","version":1,"data":{"key":"SURVIVOR","itemType":"book","title":"Untouched"}}]`))
	}))
	defer server.Close()

	// Assert the live row BEFORE syncing the trash listing. Storing a trash row
	// makes reconcileItemLifecycleTx delete the live row on equal versions, so a
	// combined check would let trash arbitration mask a live-row resurrection.
	if res := syncResource(context.Background(), syncTestClient(server.URL), db, "items", 0, false, 1, false); res.Err != nil {
		t.Fatalf("sync items: %v", res.Err)
	}
	if mirroredItemKeys(t, db, "items")["PURGED"] {
		t.Error("sync resurrected a permanently deleted item into resources; offline reads and every mirror-derived count now serve an item that 404s on both planes")
	}

	if res := syncResource(context.Background(), syncTestClient(server.URL), db, "items-trash", 0, false, 1, false); res.Err != nil {
		t.Fatalf("sync items-trash: %v", res.Err)
	}
	if mirroredItemKeys(t, db, "items-trash")["PURGED"] {
		t.Error("sync resurrected the trash row of a permanently deleted item")
	}
	// Suppression must be per key, not per page: everything else the plane
	// reported still has to land.
	if !mirroredItemKeys(t, db, "items")["SURVIVOR"] {
		t.Error("an unrelated row on the same page was dropped; the deletion marker must suppress one key, not the page")
	}
}

// The marker retires the moment the read plane stops listing the key: that is
// the delete landing, and the only evidence of it available, since the local
// API has no /deleted feed. Nothing may be left behind to inflate doctor's
// pending_writes count or to suppress a legitimate future row under that key.
func TestSyncRetiresTheDeletionMarkerOnceTheDeleteLands(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	db := syncTestOpenStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PURGED","version":1,"data":{"key":"PURGED","itemType":"book","title":"Purged"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	reapMirroredItem(db, "PURGED")

	// Zotero has synced the delete down: both listings and a keyed check
	// agree that the key is missing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Total-Results", "0")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	obs := &syncFullObservation{}
	ctx := context.WithValue(t.Context(), syncFullObservationContextKey{}, obs)
	c := syncTestClient(server.URL)
	for _, resource := range []string{"items", "items-trash"} {
		if res := syncResource(ctx, c, db, resource, 0, true, 1, false); res.Err != nil {
			t.Fatalf("full sync %s: %v", resource, res.Err)
		}
	}
	if _, settled, err := dropUnlistedPendingWrites(ctx, c, db, obs); err != nil || !settled {
		t.Fatalf("settle deletion: settled = %t, err = %v", settled, err)
	}

	pending, err := db.PendingWriteCount()
	if err != nil {
		t.Fatalf("PendingWriteCount: %v", err)
	}
	if pending != 0 {
		t.Fatalf("deletion markers outstanding after the delete landed = %d, want 0: the marker leaks", pending)
	}
	if mirroredItemKeys(t, db, "items")["PURGED"] {
		t.Error("the purged item is back in the mirror")
	}
}

// An INCREMENTAL pass must not retire the marker. There, a key the plane did
// not report is unchanged, not gone — the same asymmetry that makes
// SweepMissing safe only after a complete pass. Retiring on absence would
// clear the marker on the very first incremental sync after the delete, which
// is precisely when the read plane is still lagging, and the next full page
// would resurrect the item.
func TestIncrementalSyncKeepsAnUnconfirmedDeletionMarker(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	db := syncTestOpenStore(t)
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PURGED","version":1,"data":{"key":"PURGED","itemType":"book","title":"Purged"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	reapMirroredItem(db, "PURGED")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"key":"OTHER","version":9,"data":{"key":"OTHER","itemType":"book","title":"Edited elsewhere"}}]`))
	}))
	defer server.Close()

	if res := syncResource(context.Background(), syncTestClient(server.URL), db, "items", 1, false, 1, false); res.Err != nil {
		t.Fatalf("incremental sync: %v", res.Err)
	}

	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	if !pending["PURGED"].Deleted {
		t.Fatal("an incremental pass retired the deletion marker; absence there means unchanged, not deleted")
	}
}

// installMirrorWriteThrough installs the mirror hook exactly as the production
// entry points do (root.go, cmd/zotio-mcp), so a command test exercises the
// real mirror path instead of the hook-less unit path.
func installMirrorWriteThrough(t *testing.T) {
	t.Helper()
	previous := mirrorWriteThrough
	mirrorWriteThrough = applyMirrorWriteThrough
	t.Cleanup(func() { mirrorWriteThrough = previous })
}

func deletionMarkers(t *testing.T, db *store.Store, resource string) map[string]bool {
	t.Helper()
	pending, err := db.PendingWrites(resource)
	if err != nil {
		t.Fatalf("PendingWrites(%s): %v", resource, err)
	}
	marked := map[string]bool{}
	for id, write := range pending {
		if write.Deleted {
			marked[id] = true
		}
	}
	return marked
}

func newPermanentDeleteCmd() *cobra.Command {
	cmd := newItemsDeleteCmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	return cmd
}

// writePlane404Server answers every GET the way api.zotero.org answered for
// the connector-created key AZAZLHRV: HTTP 404 "Item does not exist". It
// records whether a DELETE was ever dispatched, because a key the write plane
// does not have must never be written to.
func writePlane404Server(t *testing.T, deleteIssued *bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			*deleteIssued = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "Item does not exist", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The report and the mirror must describe the same world. Live run
// 20260905T113310Z-5c1f3af3 purged a connector-created item and the reap wrote
// its deletion markers; a REPEAT of that command then printed a bare
// `Error: GET /items/AZAZLHRV returned HTTP 404: Item does not exist`, which
// the operator read as "the permanent delete failed" while
// `items get --data-source local` reported the item gone. Two answers to one
// question, and the error was the wrong one: a deletion marker is written only
// after the write plane reported the delete applied (ADR-0007), so that plane's
// 404 CONFIRMS the recorded delete.
//
// The fix changed the REPORT — an idempotent no-op instead of a failure. The
// mirror behaviour is unchanged and is asserted here to prove they now agree.
func TestRepeatedPermanentDeleteReportsTheConfirmedPurgeInsteadOfABare404(t *testing.T) {
	db, dbPath := reapTestStore(t)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"AZAZ0001","version":1,"data":{"key":"AZAZ0001","itemType":"journalArticle","title":"zotio release probe"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	// The earlier run that DID apply: rows reaped, deletion markers written.
	reapMirroredItem(db, "AZAZ0001")
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	installMirrorWriteThrough(t)
	deleteIssued := false
	srv := writePlane404Server(t, &deleteIssued)

	cmd := newPermanentDeleteCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	cmd.SetArgs([]string{"--permanent", "AZAZ0001"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("repeat permanent delete reported a failure for a key its own deletion marker confirms is gone: %v", err)
	}
	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v\noutput: %s", err, out.String())
	}
	if deleteIssued {
		t.Error("dispatched a DELETE for a key the write plane already reports as gone")
	}
	if env.Result == nil || env.Result.Summary.NoOp != 1 || env.Result.Summary.Failed != 0 {
		t.Fatalf("summary = %+v, want one no_op and no failures", env.Result)
	}
	detail, _ := env.Result.Items[0].Reason.(map[string]any)
	if detail["code"] != "already_deleted" {
		t.Errorf("reason = %#v, want code already_deleted naming the recorded purge", env.Result.Items[0].Reason)
	}

	db2, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()
	if mirroredItemKeys(t, db2, "items")["AZAZ0001"] {
		t.Error("the no-op report restored a purged row; the mirror must stay exactly as the applied delete left it")
	}
	if !deletionMarkers(t, db2, "items")["AZAZ0001"] || !deletionMarkers(t, db2, "items-trash")["AZAZ0001"] {
		t.Error("the no-op run dropped the deletion markers that suppress the still-listed read-plane row")
	}
}

// The inverse of the window ADR-0007 reasoned about: a key that reached the
// READ plane and never reached the write plane. An item created through the
// desktop connector is mirrored immediately and stays invisible to
// api.zotero.org for ~15-20s, so a permanent delete 404s for an item that is
// demonstrably alive. That is a real failure and stays one — reporting success
// there is the false success N4-2 caught — but the mirror must keep the row and
// write no deletion marker, and the message must say which state it found
// rather than "Item does not exist" for an item this machine can serve.
func TestPermanentDeleteOfAnUnpropagatedItemFailsAndKeepsTheMirrorRow(t *testing.T) {
	db, dbPath := reapTestStore(t)
	// The row mirrorCreatedItem writes for a connector create: no version,
	// because Zotero assigns one this process never sees.
	if _, err := db.UpsertKeyed("items", []string{"AZAZ0002"},
		[]json.RawMessage{json.RawMessage(`{"key":"AZAZ0002","data":{"key":"AZAZ0002","itemType":"journalArticle","title":"zotio release probe"}}`)}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	installMirrorWriteThrough(t)
	deleteIssued := false
	srv := writePlane404Server(t, &deleteIssued)

	cmd := newPermanentDeleteCmd()
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetOut(&bytes.Buffer{})
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	cmd.SetArgs([]string{"--permanent", "AZAZ0002"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("permanent delete reported success for an item that is still live on the read plane")
	}
	if ExitCode(err) != 3 {
		t.Errorf("ExitCode = %d, want 3 — the same not-found family the 404 contract pins; err = %v", ExitCode(err), err)
	}
	// The error body is truncated at 200 bytes, so it carries the verdict and
	// the 404 evidence; the remedy is on stderr.
	if !strings.Contains(err.Error(), "mirrored on this machine") || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Errorf("error = %v, want it to name the mirrored row rather than reading as a bare 404", err)
	}
	if !strings.Contains(stderr.String(), "connector") || !strings.Contains(stderr.String(), "read plane") {
		t.Errorf("stderr = %q, want the connector propagation window and its remedy", stderr.String())
	}
	if deleteIssued {
		t.Error("dispatched a DELETE after the version read 404'd")
	}

	db2, err2 := store.OpenWithContext(context.Background(), dbPath)
	if err2 != nil {
		t.Fatalf("reopen store: %v", err2)
	}
	defer db2.Close()
	if !mirroredItemKeys(t, db2, "items")["AZAZ0002"] {
		t.Error("a failed delete reaped the mirror row of an item that is still live on both the read plane and Zotero")
	}
	if len(deletionMarkers(t, db2, "items")) != 0 || len(deletionMarkers(t, db2, "items-trash")) != 0 {
		t.Error("a failed delete wrote a deletion marker; a marker claims the write plane no longer has the key, which no write ever established here")
	}
}

// A delete that genuinely fails on the write plane must leave the mirror
// untouched: the object still exists, so reaping its row would blind every
// mirror-derived read, and a deletion marker would suppress the row on top of
// that for as long as the desktop keeps listing it.
func TestFailedPermanentDeleteLeavesTheMirrorRowAndWritesNoMarker(t *testing.T) {
	fastRetryBackoff(t)
	db, dbPath := reapTestStore(t)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"AZAZ0003","version":7,"data":{"key":"AZAZ0003","itemType":"book","title":"Still there"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	installMirrorWriteThrough(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = w.Write([]byte(`{"key":"AZAZ0003","version":7,"data":{"key":"AZAZ0003","itemType":"book"}}`))
	}))
	defer srv.Close()

	if err := runDeleteCmd(t, newPermanentDeleteCmd(), srv.URL, "--permanent", "AZAZ0003"); err == nil {
		t.Fatal("permanent delete reported success though the write plane returned HTTP 500")
	}

	db2, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()
	if !mirroredItemKeys(t, db2, "items")["AZAZ0003"] {
		t.Error("a failed delete reaped the mirror row of an item that still exists")
	}
	if len(deletionMarkers(t, db2, "items")) != 0 || len(deletionMarkers(t, db2, "items-trash")) != 0 {
		t.Error("a failed delete wrote a deletion marker, which would suppress a live item from every mirror-derived read")
	}
}

// The trash path shares the classification and the same per-item status gate.
// A trash that fails must not mirror the item into items-trash: `items trash`
// exists to show what was just trashed, and showing an item no write ever
// touched is the same class of lie in the other direction.
func TestFailedTrashAddsNoTrashRow(t *testing.T) {
	db, dbPath := reapTestStore(t)
	if _, err := db.UpsertKeyed("items", []string{"AZAZ0005"},
		[]json.RawMessage{json.RawMessage(`{"key":"AZAZ0005","data":{"key":"AZAZ0005","itemType":"journalArticle","title":"zotio release probe"}}`)}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	installMirrorWriteThrough(t)
	patched := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patched = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "Item does not exist", http.StatusNotFound)
	}))
	defer srv.Close()

	cmd := newItemsDeleteCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := runDeleteCmd(t, cmd, srv.URL, "AZAZ0005"); err == nil {
		t.Fatal("trash reported success though the write plane never had the item")
	}
	if patched {
		t.Error("dispatched a trash PATCH after the version read 404'd")
	}

	db2, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()
	if mirroredItemKeys(t, db2, "items-trash")["AZAZ0005"] {
		t.Error("a failed trash mirrored the item into items-trash, so `items trash` would list an item nothing trashed")
	}
	if !mirroredItemKeys(t, db2, "items")["AZAZ0005"] {
		t.Error("a failed trash disturbed the live mirror row")
	}
}

// ADR-0007's original case, end to end through the command rather than through
// reapMirroredItem alone: a delete the write plane APPLIES writes the markers,
// and the next sync — reading the desktop, which keeps listing the key until
// Zotero syncs the delete down — must not resurrect the row.
func TestAppliedPermanentDeleteWritesTheMarkerAndSuppressesTheStaleRow(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	db, dbPath := reapTestStore(t)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"AZAZ0004","version":7,"data":{"key":"AZAZ0004","itemType":"book","title":"Purged"}}`),
	}); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if _, err := db.UpsertKeyed("items-trash", []string{"AZAZ0004"},
		[]json.RawMessage{json.RawMessage(`{"key":"AZAZ0004","version":7,"data":{"key":"AZAZ0004","itemType":"book","title":"Purged"}}`)}); err != nil {
		t.Fatalf("seed trash mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	installMirrorWriteThrough(t)
	writePlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = w.Write([]byte(`{"key":"AZAZ0004","version":7,"data":{"key":"AZAZ0004","itemType":"book"},"meta":{"numChildren":0}}`))
	}))
	defer writePlane.Close()

	if err := runDeleteCmd(t, newPermanentDeleteCmd(), writePlane.URL, "--permanent", "AZAZ0004"); err != nil {
		t.Fatalf("permanent delete: %v", err)
	}

	db2, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()
	if mirroredItemKeys(t, db2, "items")["AZAZ0004"] {
		t.Fatal("an applied permanent delete left its mirror row; offline reads would keep serving an item that 404s on both planes")
	}
	if !deletionMarkers(t, db2, "items")["AZAZ0004"] || !deletionMarkers(t, db2, "items-trash")["AZAZ0004"] {
		t.Fatal("an applied permanent delete wrote no deletion marker, so the next sync can resurrect the purged row")
	}

	// The read plane still lists the purged key, exactly as the desktop does
	// until Zotero syncs the delete down.
	readPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"key":"AZAZ0004","version":7,"data":{"key":"AZAZ0004","itemType":"book","title":"Purged"}},` +
			`{"key":"SURVIVOR","version":7,"data":{"key":"SURVIVOR","itemType":"book","title":"Untouched"}}]`))
	}))
	defer readPlane.Close()
	if res := syncResource(context.Background(), syncTestClient(readPlane.URL), db2, "items", 0, false, 1, false); res.Err != nil {
		t.Fatalf("sync items: %v", res.Err)
	}
	if mirroredItemKeys(t, db2, "items")["AZAZ0004"] {
		t.Error("sync resurrected the permanently deleted item inside the read-plane lag window")
	}
	if !mirroredItemKeys(t, db2, "items")["SURVIVOR"] {
		t.Error("suppression must be per key, not per page: every other row the plane reported has to land")
	}
}
