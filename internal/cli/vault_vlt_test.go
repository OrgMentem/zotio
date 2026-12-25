// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

const (
	vltCitekey = "cite1"
	vltItemKey = "ITEMKEY2"
	vltNoteKey = "NTKEYAB2"
)

// vltZotero is a stateful fake of one Zotero child note on the Web API. It
// serves the batch version map and the note, applies a PATCH only when its
// If-Unmodified-Since-Version matches the live version (412 otherwise), and
// records every request that could read or change the note.
type vltZotero struct {
	mu        sync.Mutex
	version   int
	html      string
	parent    string
	patches   []string // If-Unmodified-Since-Version of each PATCH, in order
	writes    int      // every non-GET request
	noteReads int      // GETs of the note itself
	// library is the response's `library` object: the library Zotero says
	// serves the note. Nil sends null, which identifies no library.
	library map[string]any
}

func (z *vltZotero) snapshot() (version int, html string, patches []string, writes, noteReads int) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.version, z.html, append([]string(nil), z.patches...), z.writes, z.noteReads
}

// vltServe starts z and points the CLI at it. userID, when non-empty, is the
// cached personal user ID and the Web base names that user's library, which
// makes the active library "users/<userID>"; without it the base is the
// users/0 alias and the active library is unknown.
func vltServe(t *testing.T, z *vltZotero, userID string) {
	t.Helper()
	base := "/users/0"
	if userID != "" {
		base = "/users/" + userID
	}
	vltServeAt(t, z, base, userID)
}

// vltServeAt is vltServe for a Web base path such as /groups/77.
func vltServeAt(t *testing.T, z *vltZotero, base, userID string) {
	t.Helper()
	notePath := base + "/items/" + vltNoteKey
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z.mu.Lock()
		defer z.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/items":
			_ = json.NewEncoder(w).Encode(map[string]int{vltNoteKey: z.version})
		case r.Method == http.MethodGet && r.URL.Path == notePath:
			z.noteReads++
			w.Header().Set("Last-Modified-Version", strconv.Itoa(z.version))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     vltNoteKey,
				"version": z.version,
				"library": z.library,
				"data":    map[string]string{"itemType": "note", "parentItem": z.parent, "note": z.html},
			})
		case r.Method == http.MethodGet && r.URL.Path == base+"/items/"+vltItemKey:
			// The live parent, which push reads before it plans a new note.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":  vltItemKey,
				"data": map[string]string{"key": vltItemKey, "itemType": "book"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == notePath:
			z.writes++
			pre := r.Header.Get("If-Unmodified-Since-Version")
			z.patches = append(z.patches, pre)
			if pre != strconv.Itoa(z.version) {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode PATCH body: %v", err)
			}
			z.html, _ = body["note"].(string)
			z.version++
			w.WriteHeader(http.StatusNoContent)
		default:
			z.writes++
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+base)
	t.Setenv("ZOTERO_USER_ID", "")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if userID != "" {
		writeFile(t, cfgPath, "user_id = \""+userID+"\"\n")
	}
	t.Setenv("ZOTERO_CONFIG", cfgPath)
}

// vltWriteNote writes a managed vault note bound to vltNoteKey whose last
// pushed baseline is version 5 with Notes region "local notes".
func vltWriteNote(t *testing.T, outDir, library, region string) (string, []byte) {
	t.Helper()
	st := pushState{
		Schema:      noteStateSchema,
		NoteKey:     vltNoteKey,
		NoteVersion: 5,
		SourceHash:  sha256hex("local notes"),
		RemoteHash:  sha256hex(markdownToNoteHTML(vltCitekey, "local notes")),
		Renderer:    vaultRenderer,
	}
	fm := "---\nzotero_key: " + vltItemKey + "\ncitekey: " + vltCitekey + "\n"
	if library != "" {
		fm += "zotero_library: \"" + library + "\"\n"
	}
	path := filepath.Join(outDir, vltCitekey+".md")
	writeFile(t, path, fm+"---\n\n## Notes\n"+vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n"+stateComment(st)+"\n")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return path, before
}

func vltRun(t *testing.T, newCmd func(*rootFlags) *cobra.Command, flags rootFlags, args ...string) (string, error) {
	t.Helper()
	f := flags
	cmd := newCmd(&f)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	return out.String(), err
}

func vltAssertUnchanged(t *testing.T, path string, before []byte) {
	t.Helper()
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read note: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("vault note changed:\n%s", after)
	}
}

// TestVltVaultLibraryScopeGatesEveryDirection: a vault note that records its
// Zotero library is only read or written against that library. Pull and every
// resolve direction used to skip the check push makes, so a profile or account
// switch let them overwrite a same-key note in the wrong library. A recorded
// library with no resolvable active library fails closed.
func TestVltVaultLibraryScopeGatesEveryDirection(t *testing.T) {
	yes := rootFlags{yes: true, maxChanges: -1, allowDestructive: true, asJSON: true}
	for _, tc := range []struct {
		name     string
		newCmd   func(*rootFlags) *cobra.Command
		userID   string
		region   string
		resolve  []string // resolve direction flags; nil for push/pull
		wantExit int
		wantSkip bool
	}{
		{name: "pull other library", newCmd: newVaultPullCmd, userID: "222", region: "local notes", wantSkip: true},
		{name: "pull unknown library", newCmd: newVaultPullCmd, region: "local notes", wantSkip: true},
		{name: "push unknown library", newCmd: newVaultPushCmd, region: "edited notes", wantSkip: true},
		{name: "resolve keep-vault", newCmd: newVaultResolveCmd, userID: "222", region: "edited notes", resolve: []string{"--keep-vault"}, wantExit: 9},
		{name: "resolve keep-remote", newCmd: newVaultResolveCmd, userID: "222", region: "edited notes", resolve: []string{"--keep-remote"}, wantExit: 9},
		{name: "resolve recreate", newCmd: newVaultResolveCmd, userID: "222", region: "edited notes", resolve: []string{"--keep-vault", "--recreate"}, wantExit: 9},
		{name: "resolve unknown library", newCmd: newVaultResolveCmd, region: "edited notes", resolve: []string{"--keep-vault"}, wantExit: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey}
			vltServe(t, z, tc.userID)
			outDir := t.TempDir()
			path, before := vltWriteNote(t, outDir, "users/111", tc.region)

			args := []string{"--vault", outDir}
			if tc.resolve != nil {
				args = append(append([]string{vltCitekey}, tc.resolve...), args...)
			}
			out, err := vltRun(t, tc.newCmd, yes, args...)
			if tc.wantExit != 0 {
				if code := ExitCode(err); code != tc.wantExit {
					t.Fatalf("exit = %d (err %v), want %d", code, err, tc.wantExit)
				}
			} else if err != nil {
				t.Fatalf("run: %v", err)
			}
			if tc.wantSkip {
				var report vaultWriteReport
				if err := json.Unmarshal([]byte(out), &report); err != nil {
					t.Fatalf("decode report %q: %v", out, err)
				}
				if report.Counts["skipped"] != 1 {
					t.Fatalf("report = %+v, want the note skipped", report)
				}
			}
			_, _, _, writes, noteReads := z.snapshot()
			if writes != 0 || noteReads != 0 {
				t.Fatalf("library mismatch reached the note: writes=%d noteReads=%d", writes, noteReads)
			}
			vltAssertUnchanged(t, path, before)
		})
	}

	// Control: the same fixture in its own library pulls, so the check (not
	// the fixture) is what stopped every case above.
	t.Run("pull same library applies", func(t *testing.T) {
		z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey, library: map[string]any{"type": "user", "id": 111}}
		vltServe(t, z, "111")
		outDir := t.TempDir()
		path, _ := vltWriteNote(t, outDir, "users/111", "local notes")
		if _, err := vltRun(t, newVaultPullCmd, yes, "--vault", outDir); err != nil {
			t.Fatalf("pull: %v", err)
		}
		if region, _ := extractNotesRegion(readNote(t, path)); region != "remote edit" {
			t.Fatalf("region = %q, want the pulled remote edit", region)
		}
	})
}

// TestVltVaultRefusesNoteOfAnotherParent: the state comment's note key is
// user-editable and survives copying a vault file, so a reachable key is not
// proof the note belongs to this item. Every direction must refuse a note that
// Zotero files under a different parent, before any write in either place.
func TestVltVaultRefusesNoteOfAnotherParent(t *testing.T) {
	yes := rootFlags{yes: true, maxChanges: -1, allowDestructive: true, asJSON: true}
	for _, tc := range []struct {
		name     string
		newCmd   func(*rootFlags) *cobra.Command
		resolve  []string
		wantExit int
		wantErr  string
	}{
		{name: "push", newCmd: newVaultPushCmd, wantExit: 1, wantErr: "vault push:"},
		// Also the regression guard for pull failures that were reported as
		// "vault push" failures.
		{name: "pull", newCmd: newVaultPullCmd, wantExit: 1, wantErr: "vault pull:"},
		{name: "resolve keep-vault", newCmd: newVaultResolveCmd, resolve: []string{"--keep-vault"}, wantExit: 9, wantErr: "not a child note"},
		{name: "resolve keep-remote", newCmd: newVaultResolveCmd, resolve: []string{"--keep-remote"}, wantExit: 9, wantErr: "not a child note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foreign := markdownToNoteHTML(vltCitekey, "another item's note")
			z := &vltZotero{version: 6, html: foreign, parent: "OTHERKEY"}
			vltServe(t, z, "")
			outDir := t.TempDir()
			path, before := vltWriteNote(t, outDir, "", "edited notes")

			args := []string{"--vault", outDir}
			if tc.resolve != nil {
				args = append(append([]string{vltCitekey}, tc.resolve...), args...)
			}
			_, err := vltRun(t, tc.newCmd, yes, args...)
			if code := ExitCode(err); code != tc.wantExit {
				t.Fatalf("exit = %d (err %v), want %d", code, err, tc.wantExit)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want it to contain %q", err, tc.wantErr)
			}
			_, html, _, writes, _ := z.snapshot()
			if writes != 0 || html != foreign {
				t.Fatalf("foreign note was written: writes=%d", writes)
			}
			vltAssertUnchanged(t, path, before)
			if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
				t.Fatalf("refusal wrote a conflict artifact: %v", err)
			}
		})
	}
}

// TestVltVaultPushDivergedNoteWaitsForResolve checks that planning detects
// divergent edits before any PATCH and that apply writes a conflict artifact.
// Only explicit keep-vault resolution may write the note, using the live version.
func TestVltVaultPushDivergedNoteWaitsForResolve(t *testing.T) {
	remote := markdownToNoteHTML(vltCitekey, "edited on another device")
	z := &vltZotero{version: 9, html: remote, parent: vltItemKey}
	vltServe(t, z, "")
	outDir := t.TempDir()
	path, before := vltWriteNote(t, outDir, "", "edited notes")
	yes := rootFlags{yes: true, maxChanges: -1, allowDestructive: true, asJSON: true}

	out, err := vltRun(t, newVaultPushCmd, yes, "--vault", outDir)
	if code := ExitCode(err); code != 1 {
		t.Fatalf("push exit = %d (err %v), want 1 (a conflict is a lost precondition, never 13)", code, err)
	}
	var report vaultWriteReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report %q: %v", out, err)
	}
	if len(report.Results) != 1 || report.Results[0].Status != "conflict" {
		t.Fatalf("push results = %+v, want one conflict", report.Results)
	}
	version, html, patches, _, _ := z.snapshot()
	if html != remote || version != 9 {
		t.Fatalf("push overwrote the diverged Zotero note: version=%d html=%q", version, html)
	}
	if len(patches) != 0 {
		t.Fatalf("push sent PATCHes with preconditions %v, want none", patches)
	}
	vltAssertUnchanged(t, path, before)
	confDir := filepath.Join(outDir, vaultConflictsDir)
	entries, err := os.ReadDir(confDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("conflict artifacts = %v (err %v), want 1", entries, err)
	}
	art, _ := os.ReadFile(filepath.Join(confDir, entries[0].Name()))
	if !strings.Contains(string(art), remote) {
		t.Fatalf("conflict artifact lacks the remote body:\n%s", art)
	}

	if _, err := vltRun(t, newVaultResolveCmd, yes, vltCitekey, "--keep-vault", "--vault", outDir); err != nil {
		t.Fatalf("resolve --keep-vault --yes: %v", err)
	}
	version, html, patches, _, _ = z.snapshot()
	if want := markdownToNoteHTML(vltCitekey, "edited notes"); html != want {
		t.Fatalf("resolve did not write the vault copy: html=%q", html)
	}
	if len(patches) != 1 || patches[0] != "9" {
		t.Fatalf("PATCH preconditions = %v, want exactly one at live version 9", patches)
	}
	st, err := parseStateComment(readNote(t, path))
	if err != nil || st.NoteVersion != version {
		t.Fatalf("baseline = %+v (err %v), want version %d", st, err, version)
	}
	if _, err := os.Stat(filepath.Join(confDir, entries[0].Name())); !os.IsNotExist(err) {
		t.Fatalf("resolve left the conflict artifact (err=%v)", err)
	}
}

// TestVltVaultResolveJSONReport: under --json (which --agent implies) vault
// resolve reports the same {dry_run, preview, out, counts, results[]} shape as push and
// pull, with one result row, for previews and applied resolutions alike.
func TestVltVaultResolveJSONReport(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flags       rootFlags
		dir         string
		wantPreview bool
		wantStatus  string
	}{
		{name: "keep-vault preview", flags: rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, dir: "--keep-vault", wantPreview: true, wantStatus: "would_resolve"},
		{name: "keep-vault applied", flags: rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, dir: "--keep-vault", wantStatus: "resolved"},
		{name: "keep-remote applied", flags: rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, dir: "--keep-remote", wantStatus: "resolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey}
			vltServe(t, z, "")
			outDir := t.TempDir()
			vltWriteNote(t, outDir, "", "edited notes")

			out, err := vltRun(t, newVaultResolveCmd, tc.flags, vltCitekey, tc.dir, "--vault", outDir)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			var got vaultWriteReport
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("stdout is not a JSON report: %q (%v)", out, err)
			}
			if got.Preview != tc.wantPreview || got.DryRun != tc.flags.dryRun || got.Out != outDir || got.Counts[tc.wantStatus] != 1 || len(got.Results) != 1 {
				t.Fatalf("report = %+v, want preview=%v dry_run=%v out=%q counts[%s]=1 and one result", got, tc.wantPreview, tc.flags.dryRun, outDir, tc.wantStatus)
			}
			row := got.Results[0]
			if row.Status != tc.wantStatus || row.ItemKey != vltItemKey || row.NoteKey != vltNoteKey {
				t.Fatalf("result row = %+v, want status %s item %s note %s", row, tc.wantStatus, vltItemKey, vltNoteKey)
			}
		})
	}
}

// TestVltVaultResolveRequiresAllowDestructive: a direction selects the winning
// side but is not consent to overwrite the loser, so apply without
// --allow-destructive writes nothing and the preview predicts the refusal.
func TestVltVaultResolveRequiresAllowDestructive(t *testing.T) {
	for _, dir := range []string{"--keep-vault", "--keep-remote"} {
		for _, flags := range []rootFlags{
			{asJSON: true, yes: true, maxChanges: -1},
			{asJSON: true, maxChanges: -1},
		} {
			z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey}
			vltServe(t, z, "")
			outDir := t.TempDir()
			path, before := vltWriteNote(t, outDir, "", "edited notes")

			out, err := vltRun(t, newVaultResolveCmd, flags, vltCitekey, dir, "--vault", outDir)
			if err == nil {
				t.Fatalf("%s yes=%v: resolve succeeded without --allow-destructive; output %q", dir, flags.yes, out)
			}
			if !strings.Contains(out, "destructive_opt_in_required") {
				t.Fatalf("%s yes=%v: output lacks destructive_opt_in_required: %q", dir, flags.yes, out)
			}
			if _, _, _, writes, _ := z.snapshot(); writes != 0 {
				t.Fatalf("%s yes=%v: Zotero writes = %d, want none", dir, flags.yes, writes)
			}
			vltAssertUnchanged(t, path, before)
		}
	}
}

// TestVltSyncVaultNoteTransitions covers the per-note write state machine:
// a read failure is a per-note error, preview and unchanged content never
// write, a concurrent edit is re-merged exactly once, and a second concurrent
// edit leaves the file as the other writer left it (file_busy).
func TestVltSyncVaultNoteTransitions(t *testing.T) {
	oldMeta := vaultMeta{Key: vltItemKey, CiteKey: vltCitekey, Title: "Old title", ItemType: "journalArticle"}
	newMeta := oldMeta
	newMeta.Title = "New title"
	const filename = vltCitekey + ".md"

	setHook := func(t *testing.T, fn func()) {
		t.Helper()
		old := vaultBeforeFinalCompare
		vaultBeforeFinalCompare = fn
		t.Cleanup(func() { vaultBeforeFinalCompare = old })
	}
	appendLine := func(t *testing.T, path, line string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read for concurrent edit: %v", err)
		}
		if err := os.WriteFile(path, append(b, []byte(line+"\n")...), 0o644); err != nil {
			t.Fatalf("concurrent edit: %v", err)
		}
	}
	seed := func(t *testing.T) (outDir, path string) {
		t.Helper()
		outDir = t.TempDir()
		res, err := syncVaultNote(oldMeta, nil, "obsidian", outDir, filename, false)
		if err != nil || res.Status != "created" {
			t.Fatalf("seed = %+v (err %v), want created", res, err)
		}
		return outDir, filepath.Join(outDir, filename)
	}

	t.Run("read error is a per-note error", func(t *testing.T) {
		outDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(outDir, filename), 0o755); err != nil {
			t.Fatal(err)
		}
		res, err := syncVaultNote(oldMeta, nil, "obsidian", outDir, filename, false)
		if err != nil || res.Status != "failed" || res.Note == "" {
			t.Fatalf("result = %+v (err %v), want status failed with the read error", res, err)
		}
	})

	t.Run("preview never writes", func(t *testing.T) {
		outDir := t.TempDir()
		res, err := syncVaultNote(oldMeta, nil, "obsidian", outDir, filename, true)
		if err != nil || res.Status != "created" {
			t.Fatalf("result = %+v (err %v), want created", res, err)
		}
		if _, err := os.Stat(filepath.Join(outDir, filename)); !os.IsNotExist(err) {
			t.Fatalf("preview wrote the note (err=%v)", err)
		}
	})

	t.Run("unchanged never writes", func(t *testing.T) {
		outDir, _ := seed(t)
		setHook(t, func() { t.Error("unchanged note reached a write") })
		res, err := syncVaultNote(oldMeta, nil, "obsidian", outDir, filename, false)
		if err != nil || res.Status != "unchanged" {
			t.Fatalf("result = %+v (err %v), want unchanged", res, err)
		}
	})

	t.Run("one concurrent edit is re-merged", func(t *testing.T) {
		outDir, path := seed(t)
		calls := 0
		setHook(t, func() {
			calls++
			if calls == 1 {
				appendLine(t, path, "concurrent line")
			}
		})
		res, err := syncVaultNote(newMeta, nil, "obsidian", outDir, filename, false)
		if err != nil || res.Status != "updated" {
			t.Fatalf("result = %+v (err %v), want updated", res, err)
		}
		got := readNote(t, path)
		if !strings.Contains(got, "concurrent line") || !strings.Contains(got, "New title") {
			t.Fatalf("re-merge lost an edit (calls=%d):\n%s", calls, got)
		}
		if calls != 2 {
			t.Fatalf("write attempts = %d, want 2 (one re-merge)", calls)
		}
	})

	t.Run("repeated concurrent edits leave file_busy", func(t *testing.T) {
		outDir, path := seed(t)
		calls := 0
		setHook(t, func() {
			calls++
			appendLine(t, path, "concurrent edit "+strconv.Itoa(calls))
		})
		res, err := syncVaultNote(newMeta, nil, "obsidian", outDir, filename, false)
		if err != nil || res.Status != "file_busy" {
			t.Fatalf("result = %+v (err %v), want file_busy", res, err)
		}
		if calls != 2 {
			t.Fatalf("write attempts = %d, want 2 (exactly one re-merge)", calls)
		}
		got := readNote(t, path)
		if !strings.Contains(got, "concurrent edit 2") || strings.Contains(got, "New title") {
			t.Fatalf("file_busy clobbered the concurrent edit:\n%s", got)
		}
	})
}

// A note zotio created and the operator then deleted cannot be re-created with
// its original write token: Zotero answers 412 to any reuse, deleted object or
// not, and zotio's own advice (vault resolve --recreate) would fail forever.
func TestVltVaultResolveRecreateAfterDeleteUsesAFreshWriteToken(t *testing.T) {
	const region = "local notes"
	desired := markdownToNoteHTML(vltCitekey, region)
	// The token the original push sent, already accepted by Zotero.
	used := map[string]bool{writeToken(vltItemKey, desired): true}
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/users/0/items":
			token := r.Header.Get("Zotero-Write-Token")
			posts = append(posts, token)
			if used[token] {
				http.Error(w, "write token already submitted", http.StatusPreconditionFailed)
				return
			}
			used[token] = true
			_, _ = w.Write([]byte(`{"success":{"0":"NTKEYAB9"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items/NTKEYAB9":
			w.Header().Set("Last-Modified-Version", "9")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key": "NTKEYAB9", "version": 9,
				"data": map[string]string{"itemType": "note", "parentItem": vltItemKey, "note": desired},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items":
			_, _ = w.Write([]byte(`{}`)) // no live version for the deleted note
		case r.Method == http.MethodGet:
			// The deleted note, and any child listing, are gone.
			if strings.HasSuffix(r.URL.Path, "/children") {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			http.Error(w, "not found", http.StatusNotFound)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	outDir := t.TempDir()
	path, _ := vltWriteNote(t, outDir, "", region)

	out, err := vltRun(t, newVaultResolveCmd, rootFlags{asJSON: true, yes: true, maxChanges: -1}, vltCitekey, "--keep-vault", "--recreate", "--vault", outDir)
	if err != nil {
		t.Fatalf("resolve --recreate: %v\n%s", err, out)
	}
	if len(posts) != 1 || posts[0] == writeToken(vltItemKey, desired) {
		t.Fatalf("recreate POST tokens = %v, want one POST under a token other than the original", posts)
	}
	if st, err := parseStateComment(readNote(t, path)); err != nil || st.NoteKey != "NTKEYAB9" {
		t.Fatalf("state after recreate = %+v, %v; want the new note key", st, err)
	}
}

// An unset shell variable must not turn a scoped sync into one of the library.
func TestVaultSyncRefusesEmptySelectors(t *testing.T) {
	seedVaultStore(t)
	vault := t.TempDir()
	for _, name := range []string{"collection", "tag", "item-type", "scope"} {
		_, err := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--vault", vault, "--"+name, " ")
		if ExitCode(err) != 2 {
			t.Errorf("--%s with a blank value: err = %v, want a usage error", name, err)
		}
	}
	if entries, err := os.ReadDir(vault); err != nil || len(entries) != 0 {
		t.Fatalf("a refused sync wrote %d files (%v)", len(entries), err)
	}
}

// --select can come from a profile meant for item lists. The files are written
// by then, so a selector that matches nothing in the report must not fail.
func TestWrittenFileReportsSurviveAForeignSelect(t *testing.T) {
	t.Run("vault sync", func(t *testing.T) {
		seedVaultStore(t)
		out, err := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, yes: true, maxChanges: -1, selectFields: "abstractNote"}, "--vault", t.TempDir())
		if err != nil || !strings.Contains(out, `"created"`) {
			t.Fatalf("err = %v, output = %q; want the whole report", err, out)
		}
	})
	t.Run("preview refuses", func(t *testing.T) {
		seedVaultStore(t)
		if _, err := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, maxChanges: -1, selectFields: "abstractNote"}, "--vault", t.TempDir()); ExitCode(err) != 2 {
			t.Fatalf("err = %v, want a usage error while nothing is written", err)
		}
	})
	t.Run("export snapshot", func(t *testing.T) {
		isolateSnapshotV3(t, newSnapshotV3Fixture().serveTest(t))
		out, _, err := runSnapshotV3(t, "live", "library", "--output", filepath.Join(t.TempDir(), "a.jsonl"), "--select", "abstractNote")
		if err != nil || !strings.Contains(out, "content_sha256") {
			t.Fatalf("err = %v, output = %q; want the whole report", err, out)
		}
	})
	t.Run("annotations export", func(t *testing.T) {
		helpersTestIsolateConfigEnv(t)
		annotationsExportTestServer(t)
		file := filepath.Join(t.TempDir(), "a.json")
		out, err := runRootCommandOffline(t, "annotations", "export", "--data-source", "live", "--format", "json", "--output", file, "--json", "--select", "title")
		if err != nil || !strings.Contains(out, `"format"`) {
			t.Fatalf("err = %v, output = %q; want the whole report", err, out)
		}
		if data, err := os.ReadFile(file); err != nil || !strings.Contains(string(data), `"title"`) {
			t.Fatalf("exported file = %q (%v), want the selected field", data, err)
		}
	})
}

// An unfinished first items sync would publish a package or notes with items
// and highlights missing, and nothing would say so.
func TestVaultSyncAndBundleNeedACompletedItemsSync(t *testing.T) {
	for _, args := range [][]string{{"vault", "sync"}, {"collections", "bundle"}} {
		cmd, _, err := newRootCmd(&rootFlags{}).Find(args)
		if err != nil {
			t.Fatal(err)
		}
		if !commandNeedsItemsMirror(cmd) {
			t.Errorf("%v passes preflight on a partial items mirror", args)
		}
	}
}

// A child note under an item in the trash is out of sight, and is erased with
// the item when the trash is emptied.
func TestVaultWritesRefuseANoteUnderATrashedItem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "9")
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/items"):
			_, _ = w.Write([]byte(`{}`)) // Zotero lists no trashed items here
		case strings.HasSuffix(r.URL.Path, "/items/"+vltItemKey):
			fmt.Fprintf(w, `{"key":%q,"version":9,"data":{"key":%q,"itemType":"book","deleted":1}}`, vltItemKey, vltItemKey)
		case strings.HasSuffix(r.URL.Path, "/children"):
			_, _ = w.Write([]byte(`[]`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	outDir := t.TempDir()
	path := filepath.Join(outDir, "fresh.md")
	writeFile(t, path, "---\nzotero_key: "+vltItemKey+"\ncitekey: "+vltCitekey+"\n---\n## Notes\n"+vaultNotesBegin+"\nmy thoughts\n"+vaultNotesEnd+"\n")
	before := readNote(t, path)
	for _, yes := range []bool{false, true} {
		flags := rootFlags{asJSON: true, yes: yes, maxChanges: -1}
		out, err := vltRun(t, newVaultPushCmd, flags, "--vault", outDir)
		if err != nil || !strings.Contains(out, `"skipped"`) || !strings.Contains(out, "is in the trash") {
			t.Errorf("push yes=%v: err = %v, output = %s; want the note skipped", yes, err, out)
		}
	}
	if readNote(t, path) != before {
		t.Error("a refused push changed the note file")
	}

	bound := t.TempDir()
	vltWriteNote(t, bound, "", "my thoughts")
	for _, yes := range []bool{false, true} {
		_, err := vltRun(t, newVaultResolveCmd, rootFlags{asJSON: true, yes: yes, maxChanges: -1}, vltCitekey, "--keep-vault", "--recreate", "--vault", bound)
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "is in the trash") {
			t.Errorf("resolve --recreate yes=%v: err = %v, want a refusal", yes, err)
		}
	}
}
