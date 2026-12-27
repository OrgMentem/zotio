// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// the asserting guard the capabilityOverrides comment
// promises — every override key must resolve to a real runnable command, so a
// typo'd/renamed key can't silently fall through to a wrong (e.g. keyless)
// classification in the agent-facing capability registry.

package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

func TestCapabilityOverridesResolveToRealCommands(t *testing.T) {
	entries := buildCapabilityRegistry(RootCmd())
	paths := make(map[string]bool, len(entries))
	for _, e := range entries {
		paths[e.Path] = true
	}
	for key := range capabilityOverrides {
		if !paths[key] {
			t.Errorf("capabilityOverrides key %q does not resolve to a runnable command (stale or typo'd?)", key)
		}
	}
}

// TestExplicitlyMutatingCommandsAreNeverOther is the fail-closed guarantee
// behind the registry: a command annotated mcp:read-only=false declares
// itself mutating, so reporting it as operation=other would let a consumer
// that treats other as non-write invoke a state-changing command without
// write metadata. The annotation default (baseCapabilityOperation) already
// types such commands as write; this test pins the emitted registry, not
// the helper, so a future builder rewrite cannot silently drop the floor.
func TestExplicitlyMutatingCommandsAreNeverOther(t *testing.T) {
	entries := buildCapabilityRegistry(RootCmd())
	byPath := make(map[string]capabilityEntry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	var falseWithoutEntry []string
	walkRunnableCommands(RootCmd(), func(path string, cmd *cobra.Command) {
		if cmd.Annotations["mcp:read-only"] != "false" {
			return
		}
		entry, ok := byPath[path]
		if !ok {
			falseWithoutEntry = append(falseWithoutEntry, path)
			return
		}
		if entry.Operation == "other" {
			t.Errorf("capability %q is annotated mcp:read-only=false but reports operation=other; add a complete override or fix the annotation", path)
		}
	})
	for _, path := range falseWithoutEntry {
		t.Errorf("command %q is annotated mcp:read-only=false but missing from the capability registry", path)
	}
}

// TestEveryNonReadOnlyCommandHasCapabilityOverride keeps new commands from
// regressing into operation=other unexamined: any runnable command that is
// not explicitly read-only must carry an override entry — even when the
// honest classification stays "other" (see `items open`), so the registry
// records a decision instead of a default.
func TestEveryNonReadOnlyCommandHasCapabilityOverride(t *testing.T) {
	var missing []string
	walkRunnableCommands(RootCmd(), func(path string, cmd *cobra.Command) {
		if cmd.Annotations["mcp:read-only"] == "true" {
			return
		}
		if _, ok := capabilityOverrides[path]; !ok {
			missing = append(missing, path)
		}
	})
	for _, path := range missing {
		t.Errorf("runnable non-read-only command %q has no capabilityOverrides entry; classify it (operation, write target, preconditions) so agents never see an unexamined operation=other", path)
	}
}

// TestNewlyClassifiedMutatingCommandsReportWrites pins the honest
// classifications the registry owed the previously-other commands: local
// installation writes report write/local_state, library writes report
// write/web_api, the archive alias reports sync, and `items open` keeps
// its examined other (a local UI action against no data plane).
// `workflow run` is the exception to the single-target rule: its steps can
// write any plane, so it reports a targetless destructive write.
func TestNewlyClassifiedMutatingCommandsReportWrites(t *testing.T) {
	want := map[string]capabilityEntry{
		"creators rename":  {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
		"init":             {Operation: "write", WriteTarget: localStateWriteTarget},
		"auth set-token":   {Operation: "write", WriteTarget: localStateWriteTarget},
		"auth logout":      {Operation: "write", WriteTarget: localStateWriteTarget},
		"profile save":     {Operation: "write", WriteTarget: localStateWriteTarget},
		"profile delete":   {Operation: "write", WriteTarget: localStateWriteTarget},
		"workflow archive": {Operation: "sync"},
		"workflow run":     {Operation: "write", Destructive: true},
		"items open":       {Operation: "other"},
		"import":           {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
		"feedback":         {Operation: "write", WriteTarget: localStateWriteTarget},
		"auth status":      {Operation: "read"},
		"profile list":     {Operation: "read"},
		"profile show":     {Operation: "read"},
		"profile use":      {Operation: "read"},
		"feedback list":    {Operation: "read"},
		"export":           {Operation: "read", WriteTarget: localFileWriteTarget},
	}
	entries := buildCapabilityRegistry(RootCmd())
	byPath := make(map[string]capabilityEntry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	for path, expected := range want {
		entry, ok := byPath[path]
		if !ok {
			t.Errorf("capability registry omitted %q", path)
			continue
		}
		if entry.Operation != expected.Operation || entry.WriteTarget != expected.WriteTarget || entry.Destructive != expected.Destructive {
			t.Errorf("capability %q = operation=%q write_target=%q destructive=%v, want operation=%q write_target=%q destructive=%v",
				path, entry.Operation, entry.WriteTarget, entry.Destructive, expected.Operation, expected.WriteTarget, expected.Destructive)
		}
		if len(entry.Requires) != len(expected.Requires) {
			t.Errorf("capability %q requires %q, want %q", path, entry.Requires, expected.Requires)
			continue
		}
		for i := range entry.Requires {
			if entry.Requires[i] != expected.Requires[i] {
				t.Errorf("capability %q requires %q, want %q", path, entry.Requires, expected.Requires)
				break
			}
		}
		delete(want, path)
	}
	for path := range want {
		t.Errorf("capability registry omitted %q", path)
	}
}

// TestProfileUseLeavesTheStoreUntouched pins the read classification above:
// `profile use` prints a profile's values and must not persist anything (no
// active-profile pointer, no rewrite). The store file is byte-identical
// before and after the run.
func TestProfileUseLeavesTheStoreUntouched(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{
		"demo": {Name: "demo", Values: map[string]string{"json": "true"}},
	}}); err != nil {
		t.Fatalf("seeding profile store: %v", err)
	}
	p, err := profileStorePath()
	if err != nil {
		t.Fatalf("profileStorePath: %v", err)
	}
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading seeded store: %v", err)
	}
	cmd := newProfileUseCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"demo"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("profile use demo: %v", err)
	}
	if !strings.Contains(out.String(), "demo") {
		t.Fatalf("profile use printed %q, want the profile values", out.String())
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading store after profile use: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("profile use rewrote the profile store; it must be a pure read")
	}
}

func TestMutableCapabilityOverridesHaveWriteMetadata(t *testing.T) {
	want := map[string]struct {
		target  string
		require string
	}{
		"attachments restore":             {target: "local_file", require: preconditionLiveLocalAPI},
		"attachments strip-write-markers": {target: "web_api", require: preconditionWebAPIKey},
		"creators audit fix":              {target: "web_api", require: preconditionWebAPIKey},
		"items preprint-check fix":        {target: "web_api", require: preconditionWebAPIKey},
		"vault pull":                      {target: "local_vault", require: preconditionWebAPIKey},
		"vault sync":                      {target: "local_vault", require: preconditionSyncedStore},
	}
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		expected, ok := want[entry.Path]
		if !ok {
			continue
		}
		delete(want, entry.Path)
		if entry.Operation != "write" || entry.WriteTarget != expected.target {
			t.Errorf("capability %q = operation=%q write_target=%q, want write to %q", entry.Path, entry.Operation, entry.WriteTarget, expected.target)
		}
		found := false
		for _, requirement := range entry.Requires {
			if requirement == expected.require {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("capability %q requires %q, want %q", entry.Path, entry.Requires, expected.require)
		}
	}
	for path := range want {
		t.Errorf("capability registry omitted mutable command %q", path)
	}
}

func TestCapabilityRoutesConsistentWithTopLevel(t *testing.T) {
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		if len(entry.Routes) == 0 {
			continue
		}
		if entry.Routes[0].Via != "default" {
			t.Errorf("capability %q routes[0].via = %q; the first route must be the default so it lines up with write_target", entry.Path, entry.Routes[0].Via)
		}
		want := map[string]bool{}
		for _, r := range entry.Routes[0].Requires {
			want[r] = true
		}
		got := map[string]bool{}
		for _, r := range entry.Requires {
			got[r] = true
		}
		for r := range want {
			if !got[r] {
				t.Errorf("capability %q default route requires %q but the top-level requires %v does not — the top-level fields must describe the default route", entry.Path, r, entry.Requires)
			}
		}
		for r := range got {
			if !want[r] {
				t.Errorf("capability %q top-level requires %q but the default route does not (%v) — the top-level fields must describe the default route, not a union", entry.Path, r, entry.Routes[0].Requires)
			}
		}
	}
}

func TestAttachmentsAddCarriesConnectorRoute(t *testing.T) {
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		if entry.Path != "attachments add" {
			continue
		}
		var connector *capabilityRoute
		for i := range entry.Routes {
			if entry.Routes[i].Via == "connector" {
				connector = &entry.Routes[i]
			}
		}
		if connector == nil {
			t.Fatalf("attachments add routes = %v, want a connector route", entry.Routes)
		}
		hasConnector, hasWebAPIKey := false, false
		for _, r := range connector.Requires {
			switch r {
			case preconditionDesktopConnector:
				hasConnector = true
			case preconditionWebAPIKey:
				hasWebAPIKey = true
			case preconditionZoteroFileStorage:
				t.Errorf("attachments add connector route requires %q; it uploads through the desktop connector, not the Web API file uploader", r)
			}
		}
		if !hasConnector {
			t.Errorf("attachments add connector route requires %v, want %s", connector.Requires, preconditionDesktopConnector)
		}
		if !hasWebAPIKey {
			t.Errorf("attachments add connector route requires %v, want %s for the parentItem PATCH", connector.Requires, preconditionWebAPIKey)
		}
		return
	}
	t.Fatal("capability registry omitted attachments add")
}

func TestConnectorBackedCreateCommandsCarryBothRoutes(t *testing.T) {
	want := map[string]bool{
		"items create": false,
		"import apply": false,
		"import arxiv": false,
		"import doi":   false,
		"import file":  false,
		"import isbn":  false,
		"import pmid":  false,
		"import url":   false,
	}
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		if _, ok := want[entry.Path]; !ok {
			continue
		}
		want[entry.Path] = true
		if entry.WriteTarget != "web_api" {
			t.Errorf("%s write_target = %q, want the compatible default web_api", entry.Path, entry.WriteTarget)
		}
		wantRoutes := 2
		if supportsLocalWrite(entry.Path) {
			wantRoutes = 3
		}
		if len(entry.Routes) != wantRoutes {
			t.Errorf("%s routes = %+v, want default and connector, then local where supported", entry.Path, entry.Routes)
			continue
		}
		if entry.Routes[0].Via != "default" || !stringSliceContains(entry.Routes[0].Requires, preconditionWebAPIKey) {
			t.Errorf("%s default route = %+v, want web_api_key", entry.Path, entry.Routes[0])
		}
		if entry.Routes[1].Via != "connector" || !stringSliceContains(entry.Routes[1].Requires, preconditionDesktopConnector) {
			t.Errorf("%s connector route = %+v, want desktop_connector", entry.Path, entry.Routes[1])
		}
		if stringSliceContains(entry.Routes[1].Requires, preconditionWebAPIKey) {
			t.Errorf("%s connector route requires a Web API key: %+v", entry.Path, entry.Routes[1])
		}
		if !stringSliceContains(entry.DataSources, "web") || !stringSliceContains(entry.DataSources, "live") {
			t.Errorf("%s data_sources = %v, want web and live", entry.Path, entry.DataSources)
		}
	}
	for path, found := range want {
		if !found {
			t.Errorf("capability registry omitted connector-backed create command %q", path)
		}
	}
}

func TestItemsNewCarriesConnectorRouteWithTemplateKey(t *testing.T) {
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		if entry.Path != "items new" {
			continue
		}
		if len(entry.Routes) != 3 || entry.Routes[2].Via != localWriteVia {
			t.Fatalf("items new routes = %+v, want default, connector and local", entry.Routes)
		}
		connector := entry.Routes[1]
		if connector.Via != "connector" ||
			!stringSliceContains(connector.Requires, preconditionWebAPIKey) ||
			!stringSliceContains(connector.Requires, preconditionDesktopConnector) {
			t.Fatalf("items new connector route = %+v, want web_api_key and desktop_connector", connector)
		}
		if !stringSliceContains(entry.DataSources, "web") || !stringSliceContains(entry.DataSources, "live") {
			t.Fatalf("items new data_sources = %v, want web and live", entry.DataSources)
		}
		return
	}
	t.Fatal("capability registry omitted items new")
}

// TestRoutedCapabilitiesAnnotateMCPRouteSelectors covers WRITE-routed
// capabilities. `via`/`connector-target` select a write plane, so a read
// command whose routes describe data planes (`collections export`,
// `items fulltext`, `items audit`) must NOT advertise them.
func TestRoutedCapabilitiesAnnotateMCPRouteSelectors(t *testing.T) {
	root := RootCmd()
	byPath := make(map[string]*cobra.Command)
	var walk func(*cobra.Command)
	walk = func(parent *cobra.Command) {
		for _, cmd := range parent.Commands() {
			byPath[strings.TrimPrefix(cmd.CommandPath(), root.Name()+" ")] = cmd
			walk(cmd)
		}
	}
	walk(root)

	for path, entry := range capabilityOverrides {
		if len(entry.Routes) < 2 {
			continue
		}
		cmd := byPath[path]
		if cmd == nil {
			t.Errorf("routed capability %q has no command", path)
			continue
		}
		got := cmd.Annotations["mcp:inherited-flags"]
		if entry.WriteTarget == "" {
			if got != "" {
				t.Errorf("%s has data-plane routes and no write target, but advertises route selectors %q", path, got)
			}
			continue
		}
		want := "via"
		if slices.ContainsFunc(entry.Routes, func(r capabilityRoute) bool { return r.Via == "connector" }) {
			want = "via,connector-target"
		}
		if got != want {
			t.Errorf("%s MCP inherited flags = %q, want %s", path, got, want)
		}
	}
}

// capabilityOfflineProbe declares how to exercise one DECLARED capability with
// Zotero closed. Every runnable command needs one or an entry in
// capabilityOfflineExempt, so no command and no claim goes unexamined.
//
// routes carries the extra argv for each non-default route, so a route that
// declares the live plane is checked against the invocation that actually
// selects it (`--verify-files`, `--refresh`, `--format json`).
type capabilityOfflineProbe struct {
	args   []string
	routes map[string][]string
	// planeErr pins, per route, a substring proving a refusal was about the
	// plane for commands that refuse in their own words instead of through the
	// shared precondition_unmet envelope.
	planeErr map[string]string
	// contentErr pins the refusal of a mirror-served run that the seeded
	// library cannot satisfy. Without it such a run must succeed, so a probe
	// cannot pass by failing before it reaches the mirror.
	contentErr string
}

// Placeholders resolved from the seeded mirror, so probes reference rows that
// exist instead of keys invented here.
const (
	probeItemKey       = "{item}"
	probeCollectionKey = "{collection}"
	probeTempFile      = "{tmpfile}"
	probeOutputDir     = "{outdir}"
)

var capabilityOfflineProbes = map[string]capabilityOfflineProbe{
	// Live-plane reads.
	"groups list":    {routes: map[string][]string{"live": {"groups", "list", "--data-source", "live"}}},
	"groups inspect": {routes: map[string][]string{"live": {"groups", "inspect", "12345", "--data-source", "live"}}},
	// searches run evaluates a saved search live; its local route evaluates
	// the seeded (supported) PRBESK22 definition against the mirror.
	"searches run": {
		routes: map[string][]string{
			"local": {"searches", "run", "PRBESK22", "--data-source", "local"},
			"live":  {"searches", "run", "PRBESK22", "--data-source", "live"},
		},
	},
	"items file":               {args: []string{"items", "file", probeItemKey}},
	"schema new-item-template": {args: []string{"schema", "new-item-template", "--item-type", "journalArticle"}, planeErr: map[string]string{"default": "Zotero API unreachable"}},
	// The connector commands refuse on the base URL before any request, in
	// their own wording rather than through the shared envelope.
	"import reconcile":   {args: []string{"import", "reconcile", "-"}, planeErr: map[string]string{"default": "local Zotero base URL"}},
	"import targets":     {args: []string{"import", "targets"}, planeErr: map[string]string{"default": "local Zotero base URL"}},
	"import translators": {args: []string{"import", "translators", "https://example.org/paper"}, planeErr: map[string]string{"default": "local Zotero base URL"}},
	// collections export renders live and enumerates local, which is exactly
	// the two-route claim this test exists to keep honest.
	"collections export": {
		args:   []string{"collections", "export", probeCollectionKey},
		routes: map[string][]string{"json": {"collections", "export", probeCollectionKey, "--format", "json", "--data-source", "local"}},
	},
	// items fulltext is local-first with a live --refresh escape, so neither
	// plane is required on its own and only the named routes carry claims.
	"items fulltext": {
		contentErr: "no local full text for item", // the demo library has no PDF text
		routes: map[string][]string{
			"local":   {"items", "fulltext", probeItemKey, "--data-source", "local"},
			"refresh": {"items", "fulltext", probeItemKey, "--refresh"},
		},
	},
	"items cite": {
		routes: map[string][]string{
			"style": {"items", "cite", probeItemKey, "--style", "nature"},
		},
	},
	"items bibliography": {
		args: []string{"items", "bibliography", "--scope", "library"},
		routes: map[string][]string{
			"manuscript": {"items", "bibliography", "--manuscript", probeTempFile},
		},
	},
	// Store-backed reads.
	"export snapshot":   {routes: map[string][]string{"local": {"export", "snapshot", "--data-source", "local", "--output", probeOutputDir}}},
	"library health":    {args: []string{"library", "health"}},
	"library stats":     {args: []string{"library", "stats"}},
	"library prisma":    {args: []string{"library", "prisma"}},
	"items missing-pdf": {args: []string{"items", "missing-pdf"}},
	"items duplicates":  {args: []string{"items", "duplicates"}},
	"items related":     {args: []string{"items", "related", probeItemKey}},
	"items similar":     {args: []string{"items", "similar", probeItemKey}},
	"items summarize":   {args: []string{"items", "summarize", probeItemKey}},
	"items note-template": {
		routes: map[string][]string{
			"local": {"items", "note-template", probeItemKey, "--data-source", "local"},
			"live":  {"items", "note-template", probeItemKey, "--data-source", "live"},
		},
	},
	"creators audit": {args: []string{"creators", "audit"}},
	"tags audit":     {args: []string{"tags", "audit"}},
	"tags inventory": {args: []string{"tags", "inventory"}},
	"items audit": {
		args:   []string{"items", "audit"},
		routes: map[string][]string{"verify-files": {"items", "audit", "--verify-files"}},
	},
	"items citekey-conflicts": {args: []string{"items", "citekey-conflicts"}},
	"items bibcheck": {
		args:   []string{"items", "bibcheck", probeTempFile},
		routes: map[string][]string{"citekey": {"items", "bibcheck", probeTempFile}},
	},
	// Mirror readers that refuse an unsynced library through the shared
	// precondition_unmet envelope. Each reads only the synced store.
	"items stale":        {args: []string{"items", "stale"}},
	"items venues":       {args: []string{"items", "venues"}},
	"items authors":      {args: []string{"items", "authors"}},
	"items unfiled":      {args: []string{"items", "unfiled"}},
	"library wrapped":    {args: []string{"library", "wrapped"}},
	"items find":         {args: []string{"items", "find", "--doi", "10.1/x"}},
	"collections stats":  {args: []string{"collections", "stats", probeCollectionKey}},
	"collections bundle": {args: []string{"collections", "bundle", probeCollectionKey, "--output-dir", probeOutputDir}},
	// Refuses on the missing mirror before any provider request or output write.
	// {tmpfile} already exists, so --overwrite gets past the manifest guard.
	"import monitor": {
		args: []string{"import", "monitor", "--author", "0000-0002-1825-0097", "--since", "2026-01-01", "--output", probeTempFile, "--overwrite"},
		// Past the mirror gate the run asks OpenAlex, which the test refuses.
		contentErr: "fetching OpenAlex works",
	},
	// Classify the package directory, which holds no PDFs, against the mirror.
	"import scan":    {args: []string{"import", "scan", "."}},
	"import resolve": {args: []string{"import", "resolve", "."}},
	// Writes: offline behaviour is the write guard's contract, not this test's,
	// EXCEPT where a write depends on a live READ to build its plan.
	"searches materialize": {args: []string{"searches", "materialize", "PRBESK22", "--to", probeCollectionKey, "--dry-run"}},
}

const (
	exemptWrite       = "write: a missing setup is refused by the apply-time write guard, which is not an offline read claim"
	exemptLibraryRead = "library read with no precondition: either plane can serve it, so there is no claim to verify"
	exemptLocalState  = "reads or writes only this installation (credentials, profiles, journal, feedback, setup); no Zotero plane to claim"
	exemptProbe       = "reports on the setup itself, so an unreachable Zotero is a result rather than an unmet precondition"
	exemptNoClaim     = "declares no precondition; its planes depend on arguments, a spec or a vault"
)

// capabilityOfflineExempt names every runnable command the offline test does
// not run, and why.
var capabilityOfflineExempt = map[string]string{
	"analytics":                       exemptLibraryRead,
	"annotations export":              exemptLibraryRead,
	"annotations search":              exemptLibraryRead,
	"annotations timeline":            exemptLibraryRead,
	"attachments add":                 exemptWrite,
	"attachments restore":             exemptWrite,
	"attachments strip-write-markers": exemptWrite,
	"auth local":                      exemptLocalState,
	"auth logout":                     exemptLocalState,
	"auth set-token":                  exemptLocalState,
	"auth status":                     exemptLocalState,
	"collections create":              exemptWrite,
	"collections delete":              exemptWrite,
	"collections gaps":                exemptLibraryRead,
	"collections get":                 exemptLibraryRead,
	"collections items":               exemptLibraryRead,
	"collections list":                exemptLibraryRead,
	"collections move":                exemptWrite,
	"collections subcollections":      exemptLibraryRead,
	"collections tags":                exemptLibraryRead,
	"collections top":                 exemptLibraryRead,
	"collections update":              exemptWrite,
	"creators audit fix":              exemptWrite,
	"creators rename":                 exemptWrite,
	"demo":                            exemptLocalState,
	"desktop status":                  exemptProbe,
	"desktop wait":                    exemptProbe,
	"doctor":                          exemptProbe,
	"export":                          exemptLibraryRead,
	"export snapshot verify":          "verifies a lockfile artifact produced by a prior export run; its own tests cover the offline read",
	"feedback":                        exemptLocalState,
	"feedback list":                   exemptLocalState,
	"import":                          exemptWrite,
	"import apply":                    exemptWrite,
	"import arxiv":                    exemptWrite,
	"import discover":                 "chases citations through external metadata providers, a plane no precondition in this vocabulary describes",
	"import doi":                      exemptWrite,
	"import file":                     exemptWrite,
	"import isbn":                     exemptWrite,
	"import pdf":                      exemptWrite,
	"import pmid":                     exemptWrite,
	"import snapshot":                 exemptWrite,
	"import url":                      exemptWrite,
	"init":                            exemptLocalState,
	"items add-to-collection":         exemptWrite,
	"items annotations":               exemptLibraryRead,
	"items children":                  exemptLibraryRead,
	"items collections-of":            exemptLibraryRead,
	"items create":                    exemptWrite,
	"items delete":                    exemptWrite,
	"items duplicates resolve":        exemptWrite,
	"items enrich":                    exemptWrite,
	"items get":                       exemptLibraryRead,
	"items list":                      exemptLibraryRead,
	"items move":                      exemptWrite,
	"items new":                       exemptWrite,
	"items open":                      exemptNoClaim,
	"items preprint-check":            exemptLibraryRead,
	"items preprint-check fix":        exemptWrite,
	"items recent":                    exemptLibraryRead,
	"items restore":                   exemptWrite,
	"items retract-check":             "checks every DOI against Crossref's Retraction Watch data, a plane no precondition in this vocabulary describes",
	"items tags":                      exemptLibraryRead,
	"items tags add":                  exemptWrite,
	"items tags list":                 exemptLibraryRead,
	"items tags remove":               exemptWrite,
	"items top":                       exemptLibraryRead,
	"items trash":                     exemptLibraryRead,
	"items trash empty":               exemptWrite,
	"items update":                    exemptWrite,
	"journal list":                    exemptLocalState,
	"journal show":                    exemptLocalState,
	"journal undo":                    exemptWrite,
	"profile delete":                  exemptLocalState,
	"profile list":                    exemptLocalState,
	"profile save":                    exemptLocalState,
	"profile show":                    exemptLocalState,
	"profile use":                     exemptLocalState,
	"reading-list":                    exemptLibraryRead,
	"reading-list add":                exemptWrite,
	"reading-list done":               exemptWrite,
	"reading-list start":              exemptWrite,
	"schema creator-fields":           exemptNoClaim,
	"schema drift":                    exemptNoClaim,
	"schema item-fields":              exemptNoClaim,
	"schema item-type-creator-types":  exemptNoClaim,
	"schema item-type-fields":         exemptNoClaim,
	"schema item-types":               exemptNoClaim,
	"search":                          exemptLibraryRead,
	"searches get":                    exemptLibraryRead,
	"searches list":                   exemptLibraryRead,
	"sync":                            exemptNoClaim,
	"tags audit fix":                  exemptWrite,
	"tags delete":                     exemptWrite,
	"tags get":                        exemptLibraryRead,
	"tags list":                       exemptLibraryRead,
	"tags prune":                      exemptWrite,
	"tags rename":                     exemptWrite,
	"tail":                            exemptNoClaim,
	"vault audit":                     exemptNoClaim,
	"vault conflicts":                 exemptNoClaim,
	"vault pull":                      exemptWrite,
	"vault push":                      exemptWrite,
	"vault resolve":                   exemptWrite,
	"vault sync":                      exemptWrite,
	"version":                         exemptLocalState,
	"watch":                           exemptNoClaim,
	"which":                           exemptLocalState,
	"workflow archive":                exemptNoClaim,
	"workflow run":                    exemptNoClaim,
	"workflow status":                 exemptLocalState,
}

func TestNoteTemplateCapabilityDeclaresConditionalDataSources(t *testing.T) {
	entry := capabilityOverrides["items note-template"]
	if len(entry.Requires) != 0 {
		t.Fatalf("items note-template requires = %v, want no unconditional precondition", entry.Requires)
	}

	got := make(map[string][]string, len(entry.Routes))
	for _, route := range entry.Routes {
		got[route.Via] = route.Requires
	}
	if requires := got["default"]; len(requires) != 0 {
		t.Fatalf("default route requires = %v, want source-selected fallback", requires)
	}
	if requires := got["local"]; !slices.Equal(requires, []string{preconditionSyncedStore}) {
		t.Fatalf("local route requires = %v, want [%s]", requires, preconditionSyncedStore)
	}
	if requires := got["live"]; !slices.Equal(requires, []string{preconditionLiveLocalAPI}) {
		t.Fatalf("live route requires = %v, want [%s]", requires, preconditionLiveLocalAPI)
	}
}

// Word and LibreOffice manuscripts do not need Better BibTeX, so the registry
// must not claim it unconditionally. The citation-key formats carry it on a
// route that the offline probe selects with a .tex manuscript.
func TestBibcheckCapabilityScopesBetterBibTeXToCitekeyRoute(t *testing.T) {
	entry := capabilityOverrides["items bibcheck"]
	if !slices.Equal(entry.Requires, []string{preconditionSyncedStore}) {
		t.Fatalf("items bibcheck requires = %v, want only [%s]", entry.Requires, preconditionSyncedStore)
	}
	got := make(map[string][]string, len(entry.Routes))
	for _, route := range entry.Routes {
		got[route.Via] = route.Requires
	}
	if !slices.Equal(got["default"], []string{preconditionSyncedStore}) {
		t.Fatalf("default route requires = %v, want [%s]", got["default"], preconditionSyncedStore)
	}
	if !slices.Equal(got["citekey"], []string{preconditionSyncedStore, preconditionBetterBibTeX}) {
		t.Fatalf("citekey route requires = %v, want [%s %s]", got["citekey"], preconditionSyncedStore, preconditionBetterBibTeX)
	}
}

// TestCapabilityRequiresMatchesOfflineBehaviour is the drift gate for the
// registry's central promise: what a command DECLARES is what it can actually
// do with Zotero closed.
//
// Each declared capability runs against a synced mirror on an unreachable base
// URL, with central preflight switched off. Preflight has to be off: it refuses
// on the strength of the declaration itself, so with it on an over-claim
// (declaring the live plane for a read the mirror serves) would be masked by
// the very claim under test.
//
// The verdict per entry/route:
//   - claims local  -> the run must NOT fail on a plane (no network error, no
//     live/connector refusal). Data-absence and other content errors are fine:
//     the claim is about the plane, not the library's contents.
//   - claims live only -> the run MUST fail on a plane. Succeeding is silent
//     degradation; failing for another reason means the mirror could have
//     served it and the entry over-claims.
func TestCapabilityRequiresMatchesOfflineBehaviour(t *testing.T) {
	registered := map[string]bool{}
	for _, entry := range buildCapabilityRegistry(RootCmd()) {
		registered[entry.Path] = true
		probe, probed := capabilityOfflineProbes[entry.Path]
		reason, exempt := capabilityOfflineExempt[entry.Path]
		if probed == exempt {
			t.Errorf("capability %q (requires %v) needs exactly one of capabilityOfflineProbes or capabilityOfflineExempt", entry.Path, entry.Requires)
			continue
		}
		if exempt {
			if reason == "" {
				t.Errorf("capabilityOfflineExempt[%q] gives no reason", entry.Path)
			}
			continue
		}
		if len(entry.Requires) == 0 && !anyRouteDeclares(entry.Routes) {
			t.Errorf("capability %q declares neither top-level preconditions nor any route precondition; the entry claims nothing", entry.Path)
			continue
		}
		for _, route := range entry.Routes {
			if route.Via == "default" || len(route.Requires) == 0 {
				continue
			}
			if _, ok := probe.routes[route.Via]; !ok {
				t.Errorf("capability %q route %q declares %v but the probe has no argv selecting that route", entry.Path, route.Via, route.Requires)
			}
		}

		// An entry whose top-level Requires is empty makes no unconditional
		// claim (items fulltext: neither plane is required on its own), so
		// there is nothing to verify for the default invocation. Its named
		// routes carry the claims and are probed below.
		if len(entry.Requires) > 0 {
			t.Run(entry.Path, func(t *testing.T) {
				assertCapabilityOfflineClaim(t, entry.Path, "default", entry.Requires, probe)
			})
		}
		for _, route := range entry.Routes {
			if route.Via == "default" || len(route.Requires) == 0 {
				continue
			}
			if _, ok := probe.routes[route.Via]; !ok {
				continue
			}
			t.Run(entry.Path+" via "+route.Via, func(t *testing.T) {
				assertCapabilityOfflineClaim(t, entry.Path, route.Via, route.Requires, probe)
			})
		}
	}
	for _, path := range slices.Concat(slices.Collect(maps.Keys(capabilityOfflineProbes)), slices.Collect(maps.Keys(capabilityOfflineExempt))) {
		if !registered[path] {
			t.Errorf("offline probe or exemption %q does not name a runnable command", path)
		}
	}
}

func anyRouteDeclares(routes []capabilityRoute) bool {
	for _, r := range routes {
		if len(r.Requires) > 0 {
			return true
		}
	}
	return false
}

func assertCapabilityOfflineClaim(t *testing.T, path, via string, requires []string, probe capabilityOfflineProbe) {
	t.Helper()
	args := probe.args
	if via != "default" {
		args = probe.routes[via]
	}
	if len(args) == 0 {
		t.Fatalf("capability %q route %q has an empty probe argv", path, via)
	}
	fixture := seedCapabilityProbeStore(t)
	out, err := runRootCommandOffline(t, resolveProbeArgs(t, args, fixture)...)
	planeFailure, detail := offlinePlaneFailure(out, err, probe.planeErr[via])

	if capabilityClaimsLocal(requires) {
		if planeFailure {
			t.Fatalf("%s (route %q) declares %v, which includes a mirror-served plane, but it failed offline on the plane: %s\noutput: %s",
				path, via, requires, detail, out)
		}
		switch {
		case probe.contentErr == "" && err != nil:
			t.Fatalf("%s (route %q) declares %v but the probe failed before showing the mirror serves it: %v\noutput: %s",
				path, via, requires, err, out)
		case probe.contentErr != "" && (err == nil || !strings.Contains(err.Error(), probe.contentErr)):
			t.Fatalf("%s (route %q): want the content refusal %q, got %v\noutput: %s", path, via, probe.contentErr, err, out)
		}
		return
	}
	if err == nil {
		t.Fatalf("%s (route %q) declares live-only %v but succeeded with Zotero closed — either the claim is wrong or this is a silent empty success\noutput: %s",
			path, via, requires, out)
	}
	if !planeFailure {
		t.Fatalf("%s (route %q) declares live-only %v but offline it failed for an unrelated reason (%v); if the mirror can serve this read, the entry over-claims\noutput: %s",
			path, via, requires, err, out)
	}
}

// capabilityClaimsLocal reports whether a precondition set can be satisfied by
// the synced mirror alone. It mirrors dataSourcesForRequires rather than
// re-deriving it, so the test and the emitted registry agree by construction.
func capabilityClaimsLocal(requires []string) bool {
	for _, ds := range dataSourcesForRequires(requires) {
		if ds == "local" {
			return true
		}
	}
	return false
}

// offlinePlaneFailure reports whether a failure was caused by an unreachable
// live plane rather than by the library's contents. planeErr carries the
// command's own refusal wording for the commands that do not use the shared
// precondition_unmet envelope.
func offlinePlaneFailure(out string, err error, planeErr string) (bool, string) {
	if err == nil {
		return false, ""
	}
	if isNetworkError(err) {
		return true, "unreachable live API"
	}
	var env preconditionUnmetEnvelope
	if json.Unmarshal([]byte(out), &env) == nil && env.Kind == "precondition_unmet" {
		switch env.Precondition {
		case preconditionLiveLocalAPI, preconditionDesktopConnector, preconditionWebAPIKey:
			return true, "precondition_unmet " + env.Precondition
		}
	}
	for _, plane := range []string{preconditionLiveLocalAPI, preconditionDesktopConnector, preconditionWebAPIKey} {
		if strings.Contains(err.Error(), plane) {
			return true, "refusal naming " + plane
		}
	}
	if planeErr != "" && strings.Contains(err.Error(), planeErr) {
		return true, "refusal matching " + planeErr
	}
	return false, ""
}

type capabilityProbeFixture struct {
	itemKey       string
	collectionKey string
}

// seedCapabilityProbeStore builds the synced mirror every probe runs against:
// the bundled demo library plus one saved-search DEFINITION, which is what sync
// actually stores for a saved search (never its membership).
func seedCapabilityProbeStore(t *testing.T) capabilityProbeFixture {
	t.Helper()
	isolateDemoEnv(t, "0")
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir store dir: %v", err)
	}
	if _, err := seedDemoStore(t.Context(), dbPath); err != nil {
		t.Fatalf("seed demo library: %v", err)
	}
	db, err := store.OpenWithContext(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if _, _, err := db.UpsertBatch("searches", []json.RawMessage{
		json.RawMessage(`{"key":"PRBESK22","version":1,"data":{"key":"PRBESK22","name":"probe search","conditions":[{"condition":"title","operator":"contains","value":"a"}]}}`),
	}); err != nil {
		t.Fatalf("seed saved search: %v", err)
	}
	if err := db.SaveSyncState("searches", "", 1); err != nil {
		t.Fatalf("record searches sync state: %v", err)
	}
	qs := localQueryStore{db}
	// Demo item ids are citekey-shaped and fail key validation, so the
	// probe item is a copy of the first demo item under a valid Zotero key.
	const probeItemID = "PRBITM22"
	rows, err := qs.QueryRawContext(t.Context(), `SELECT data FROM resources WHERE resource_type='items' AND json_extract(data,'$.data.itemType') NOT IN ('attachment','annotation','note') ORDER BY id LIMIT 1`)
	if err != nil || len(rows) == 0 {
		t.Fatalf("read demo item to copy: %v", err)
	}
	var copied map[string]any
	if err := json.Unmarshal([]byte(sqlStringValue(rows[0]["data"])), &copied); err != nil {
		t.Fatalf("decode demo item: %v", err)
	}
	copied["key"] = probeItemID
	if inner, ok := copied["data"].(map[string]any); ok {
		inner["key"] = probeItemID
	}
	copiedRaw, err := json.Marshal(copied)
	if err != nil {
		t.Fatalf("encode probe item: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{copiedRaw}); err != nil {
		t.Fatalf("seed probe item: %v", err)
	}
	fixture := capabilityProbeFixture{
		itemKey:       probeItemID,
		collectionKey: probeFirstKey(t, qs, `SELECT id AS key FROM resources WHERE resource_type='collections' ORDER BY id LIMIT 1`),
	}
	if fixture.itemKey == "" || fixture.collectionKey == "" {
		t.Fatalf("demo fixture seeded no item/collection to probe with: %+v", fixture)
	}
	return fixture
}

func probeFirstKey(t *testing.T, qs localQueryStore, query string) string {
	t.Helper()
	rows, err := qs.QueryRawContext(t.Context(), query)
	if err != nil {
		t.Fatalf("probe fixture query: %v", err)
	}
	if len(rows) == 0 {
		return ""
	}
	return sqlStringValue(rows[0]["key"])
}

func resolveProbeArgs(t *testing.T, args []string, fixture capabilityProbeFixture) []string {
	t.Helper()
	out := make([]string, 0, len(args))
	for _, arg := range args {
		switch arg {
		case probeItemKey:
			out = append(out, fixture.itemKey)
		case probeCollectionKey:
			out = append(out, fixture.collectionKey)
		case probeOutputDir:
			out = append(out, filepath.Join(t.TempDir(), "bundle"))
		case probeTempFile:
			path := filepath.Join(t.TempDir(), "manuscript.tex")
			if err := os.WriteFile(path, []byte(`\cite{probeKey}`), 0o600); err != nil {
				t.Fatalf("write probe manuscript: %v", err)
			}
			out = append(out, path)
		default:
			out = append(out, arg)
		}
	}
	return out
}

// runRootCommandOffline executes one command through a fresh root tree with the
// central preflight gate disabled, so what is measured is the command's own
// offline behaviour. The annotation goes on the root because
// commandPreflightSkipped walks the parent chain.
func runRootCommandOffline(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := RootCmd()
	if root.Annotations == nil {
		root.Annotations = map[string]string{}
	}
	root.Annotations[preflightAnnotationKey] = preflightAnnotationSkip
	root.SilenceErrors, root.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"--json", "--timeout", "5s"}, args...))
	err := root.Execute()
	return out.String(), err
}

// Every mcp:writes-files command reports write_target local_file and keeps the
// operation its library effect earns (papio parses both).
func TestFileWritersReportLocalFileWriteTarget(t *testing.T) {
	registry := buildCapabilityRegistry(RootCmd())
	byPath := make(map[string]capabilityEntry, len(registry))
	for _, e := range registry {
		byPath[e.Path] = e
	}
	seen := 0
	walkRunnableCommands(RootCmd(), func(path string, cmd *cobra.Command) {
		if !commandWritesFiles(cmd) {
			return
		}
		seen++
		entry := byPath[path]
		if entry.WriteTarget != localFileWriteTarget {
			t.Errorf("%s writes files but write_target = %q, want %q", path, entry.WriteTarget, localFileWriteTarget)
		}
		if base := baseCapabilityOperation(cmd.Annotations["mcp:read-only"]); entry.Operation != base && capabilityOverrides[path].Operation == "" {
			t.Errorf("%s operation = %q, want the annotation-derived %q", path, entry.Operation, base)
		}
	})
	if seen == 0 {
		t.Fatal("no mcp:writes-files commands found; the walk is broken")
	}
}

// Destructive is the --allow-destructive consent boundary: the command removes
// or overwrites data that zotio cannot restore. It is not the set of changes
// `journal undo` refuses, which also holds edits such as `items update`.
func TestCapabilityDestructiveSetIsTheConsentBoundary(t *testing.T) {
	want := []string{
		"collections delete",
		"creators audit fix",
		"creators rename",
		"import snapshot",
		"items delete",
		"items duplicates resolve",
		"items trash empty",
		"vault resolve",
		"workflow run",
	}
	var got []string
	for _, e := range buildCapabilityRegistry(RootCmd()) {
		if e.Destructive {
			got = append(got, e.Path)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("destructive commands = %v, want %v", got, want)
	}
}

// The mirror readers named by the unsynced-store audit declare the synced_store
// precondition, so the central preflight exits 9 with the envelope.
func TestMirrorReadersDeclareSyncedStore(t *testing.T) {
	for _, path := range []string{
		"items retract-check", "items stale", "collections stats", "items venues",
		"items authors", "items unfiled", "library wrapped", "items find",
		"items enrich", "collections bundle",
	} {
		entry, ok := capabilityOverrides[path]
		if !ok || !stringSliceContains(entry.Requires, preconditionSyncedStore) {
			t.Errorf("capabilityOverrides[%q].Requires = %v, want it to include %s", path, entry.Requires, preconditionSyncedStore)
		}
	}
}
