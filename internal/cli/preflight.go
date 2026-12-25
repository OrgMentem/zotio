// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Central capability-registry preflight enforcement for cheap, declared setup
// requirements. The registry is the policy surface; this file is the runtime
// guard that turns unmet preconditions into uniform exit-9 refusals.

package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

const (
	preflightAnnotationKey  = "zotio:preflight"
	preflightAnnotationSkip = "skip"
)

type preconditionUnmetEnvelope struct {
	Kind                  string   `json:"kind"`
	Code                  int      `json:"code"`
	Message               string   `json:"message"`
	Capability            string   `json:"capability"`
	Precondition          string   `json:"precondition"`
	Detail                string   `json:"detail"`
	Remediation           []string `json:"remediation"`
	RetryAfterRemediation bool     `json:"retry_after_remediation"`
}

type preconditionChecker func(context.Context, *rootFlags, *cobra.Command, capabilityEntry) (bool, string, error)

var preconditionCheckers = map[string]preconditionChecker{
	preconditionSyncedStore:       checkSyncedStorePrecondition,
	preconditionWebAPIKey:         checkWebAPIKeyPrecondition,
	preconditionLiveLocalAPI:      checkLiveLocalAPIPrecondition,
	preconditionBetterBibTeX:      checkBetterBibTeXPrecondition,
	preconditionDesktopConnector:  checkDesktopConnectorPrecondition,
	preconditionZoteroFileStorage: checkZoteroFileStoragePrecondition,
}

// preconditionRemediators supply remediation that depends on WHY a
// precondition failed rather than on the precondition alone. A precondition
// without an entry here falls back to preconditionRemediation's static list.
//
// The storage guard needs this: it refuses for several distinct reasons, and
// the useful next step differs for each, down to naming the specific Zotero
// profile whose configuration produced the verdict.
var preconditionRemediators = map[string]func(context.Context, *rootFlags) []string{
	preconditionZoteroFileStorage: func(ctx context.Context, flags *rootFlags) []string {
		return storedUploadRefusalSteps(storedUploadDecision(ctx, flags, storedUploadRouteUnknown))
	},
}

// remediationFor resolves the remediation for one failed precondition.
func remediationFor(ctx context.Context, flags *rootFlags, precondition string) []string {
	if demoActive() {
		switch precondition {
		case preconditionLiveLocalAPI, preconditionWebAPIKey, preconditionDesktopConnector:
			return []string{"Unset ZOTIO_DEMO to use your own library, then retry."}
		}
	}
	if resolve := preconditionRemediators[precondition]; resolve != nil {
		if steps := resolve(ctx, flags); len(steps) > 0 {
			return steps
		}
	}
	return preconditionRemediation(precondition)
}

func init() {
	validateCapabilityPreconditions()
}

func validateCapabilityPreconditions() {
	for path, entry := range capabilityOverrides {
		for _, req := range entry.Requires {
			if _, ok := preconditionCheckers[req]; !ok {
				panic(fmt.Sprintf("capabilityOverrides[%q] declares unknown precondition %q", path, req))
			}
		}
	}
}

func runCapabilityPreflight(cmd *cobra.Command, flags *rootFlags) error {
	if cmd == nil || flags == nil || commandPreflightSkipped(cmd) {
		return nil
	}
	return runDeclaredCapabilityPreflight(cmd, flags)
}

// runDeclaredCapabilityPreflight also serves commands that defer their
// declared requirements until RunE, after profile-dependent usage validation.
func runDeclaredCapabilityPreflight(cmd *cobra.Command, flags *rootFlags) error {
	if cmd == nil || flags == nil {
		return nil
	}
	path := commandRegistryPath(cmd)
	if path == "" {
		return nil
	}
	entry, ok := capabilityOverrides[path]
	if !ok || len(entry.Requires) == 0 {
		return nil
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	for _, req := range entry.Requires {
		if !preconditionEnforcedAtPreflight(entry, req) {
			continue
		}
		checker := preconditionCheckers[req]
		ok, detail, err := checker(ctx, flags, cmd, entry)
		if err != nil {
			return err
		}
		if !ok {
			return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, path, req, detail,
				commandPreconditionRemediation(ctx, flags, cmd, req))
		}
	}
	return nil
}

func commandPreconditionRemediation(ctx context.Context, flags *rootFlags, cmd *cobra.Command, req string) []string {
	if req == preconditionSyncedStore && commandNeedsItemsMirror(cmd) {
		return librarySyncRemediation(flags, importItemsMirrorRemediation(), "zotio sync --resources items")
	}
	return remediationFor(ctx, flags, req)
}

func preconditionEnforcedAtPreflight(entry capabilityEntry, precondition string) bool {
	if precondition == preconditionWebAPIKey && entry.Operation == "write" {
		// Mutating commands must remain preview-first: a missing key is enforced by
		// the apply-time write guard, not before a --dry-run plan can be produced.
		return false
	}
	return true
}

func commandPreflightSkipped(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Annotations != nil && c.Annotations[preflightAnnotationKey] == preflightAnnotationSkip {
			return true
		}
	}
	return false
}

func commandRegistryPath(cmd *cobra.Command) string {
	if cmd == nil || cmd.Root() == nil || cmd == cmd.Root() {
		return ""
	}
	return strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()+" ")
}

// preconditionUnmetKind marks a command that refused to start: its output is
// the refusal, not a result.
const preconditionUnmetKind = "precondition_unmet"

// emitPreconditionUnmetWithRemediation is emitPreconditionUnmet for callers
// whose remediation depends on WHY the precondition failed rather than on the
// precondition alone. The storage guard refuses for several distinct reasons
// and the useful next step differs for each.
func emitPreconditionUnmetWithRemediation(w io.Writer, flags *rootFlags, capability, precondition, detail string, remediation []string) error {
	detail = sanitizeForTerminal(detail)
	message := fmt.Sprintf("%s requires %s: %s", capability, precondition, detail)
	env := preconditionUnmetEnvelope{
		Kind:                  preconditionUnmetKind,
		Code:                  9,
		Message:               message,
		Capability:            capability,
		Precondition:          precondition,
		Detail:                detail,
		Remediation:           remediation,
		RetryAfterRemediation: true,
	}
	if writePreconditionUnmetEnvelope(w, flags, env) {
		// The machine-readable envelope already carries the remediation, so the
		// error stays a single line for logs. The central printer must not print
		// it a second time.
		return markRendered(&cliError{code: 9, err: errors.New(message), kind: preconditionUnmetKind})
	}
	return &cliError{
		code:   9,
		err:    errors.New(humanPreconditionMessage(capability, precondition, detail, remediation)),
		kind:   preconditionUnmetKind,
		fields: preconditionEnvelopeFields(env),
	}
}

// humanPreconditionMessage renders the failure the way a person needs to read
// it: what is wrong, then what to do about it. The remediation used to be
// reachable only under --json, which meant the terminal told operators they
// were blocked and never how to proceed.
func humanPreconditionMessage(capability, precondition, detail string, remediation []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s requires %s.\n\n%s.", capability, precondition, strings.TrimRight(detail, "."))
	if len(remediation) == 0 {
		return b.String()
	}
	b.WriteString("\n\nWhat to do instead:")
	for _, step := range remediation {
		fmt.Fprintf(&b, "\n  - %s", sanitizeForTerminal(step))
	}
	return b.String()
}

// writePreconditionUnmetEnvelope reports whether it wrote the machine-readable
// envelope, so the caller knows whether the remediation still needs saying.
func writePreconditionUnmetEnvelope(w io.Writer, flags *rootFlags, env preconditionUnmetEnvelope) bool {
	if flags == nil || !flags.asJSON || w == nil {
		return false
	}
	if flags.quiet {
		// --quiet prints nothing; the exit code is the answer.
		return true
	}
	_ = json.NewEncoder(w).Encode(env)
	return true
}

// preconditionEnvelopeFields flattens the envelope into the extra fields the
// central error printer merges, so a precondition failure that did not print
// its own envelope (piped output without --json) still reaches stdout with all
// of its fields.
func preconditionEnvelopeFields(env preconditionUnmetEnvelope) map[string]any {
	raw, err := json.Marshal(env)
	if err != nil {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func preconditionRemediation(precondition string) []string {
	switch precondition {
	case preconditionSyncedStore:
		return []string{
			"Run 'zotio sync' to populate the local store.",
			"If this is a group library, pass --group <id> or set ZOTERO_GROUP before syncing and retrying.",
		}
	case preconditionWebAPIKey:
		return []string{
			"Create a Zotero API key at https://www.zotero.org/settings/keys.",
			"Set it with: export ZOTERO_API_KEY=<key>, or save it with: printf %s \"$ZOTERO_API_KEY\" | zotio auth set-token --stdin.",
			"Run 'zotio doctor' to see which key and library it uses, then retry.",
		}
	case preconditionLiveLocalAPI:
		return []string{
			"Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero'.",
			"Run 'zotio doctor --ensure-live --launch' to start Zotero and verify the local API, then retry.",
		}
	case preconditionBetterBibTeX:
		return []string{
			"Install the Zotero Better BibTeX extension and let Zotero assign citation keys.",
			"Run 'zotio sync --resources items --full' after Better BibTeX updates the library, then retry.",
		}
	case preconditionDesktopConnector:
		return []string{
			"Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero'.",
			"Use a local Zotero base URL (the default http://localhost:23119/api/users/0) and retry after 'zotio doctor' reports the desktop connector reachable.",
		}
	case preconditionLocalWriteKey:
		return []string{"Run 'zotio auth local' and choose \"Always Allow\" in Zotero 10 or later, then retry."}
	case preconditionZoteroFileStorage:
		return storedUploadRefusalRemediation(storedUploadReasonWebDAV)
	default:
		return []string{"Fix the declared setup precondition, then retry."}
	}
}

func checkSyncedStorePrecondition(ctx context.Context, _ *rootFlags, cmd *cobra.Command, _ capabilityEntry) (bool, string, error) {
	db, err := defaultDBPath("zotio")
	if err != nil {
		return false, fmt.Sprintf("resolving local store path: %v", err), nil
	}
	s, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return false, fmt.Sprintf("local store at %s cannot be opened: %v", db, err), nil
	}
	if s == nil {
		return false, fmt.Sprintf("local store not found at %s", db), nil
	}
	defer s.Close()
	// These commands inspect items, not arbitrary mirrored resources. An
	// empty completed items pass is ready; an unfinished first pass is not.
	if commandNeedsItemsMirror(cmd) {
		ready, detail, err := importItemsMirrorReady(ctx, s)
		if !ready && err == nil && !strings.HasPrefix(commandRegistryPath(cmd), "import ") {
			detail = "the items mirror has no completed sync pass, so results would cover only part of the library"
		}
		return ready, detail, err
	}
	state, err := readSyncHintState(s, "")
	if err != nil {
		return false, fmt.Sprintf("local store sync state cannot be read: %v", err), nil
	}
	if !state.hasState {
		return false, "local store has no completed sync checkpoint", nil
	}
	status, err := s.Status()
	if err != nil {
		return false, fmt.Sprintf("local store contents cannot be counted: %v", err), nil
	}
	total := 0
	for resource, count := range status {
		// The schema is the same for every account: a key without access to the
		// library still mirrors it.
		if !strings.HasPrefix(resource, "schema") {
			total += count
		}
	}
	if total == 0 {
		// An empty library is synced too: its items pass is complete.
		if ready, _, err := importItemsMirrorReady(ctx, s); err != nil || ready {
			return ready, "", err
		}
		return false, "local store is present but contains no synced resources", nil
	}
	return true, "", nil
}

// commandNeedsItemsMirror lists the commands whose answer is wrong, not just
// short, on a partial items mirror: an audit that saw no items reports none
// broken.
func commandNeedsItemsMirror(cmd *cobra.Command) bool {
	if cmd != nil {
		switch commandRegistryPath(cmd) {
		case "import scan", "import resolve", "import discover", "import monitor", "items find",
			"items duplicates", "items duplicates resolve",
			"items audit", "items authors", "items bibcheck", "items retract-check",
			"items venues", "items stale", "library wrapped", "collections bundle", "vault sync",
			"items citekey-conflicts", "items missing-pdf", "items unfiled",
			"items similar", "items summarize",
			"tags audit", "tags audit fix", "tags inventory", "tags prune",
			"creators audit", "creators audit fix", "creators rename":
			return true
		}
	}
	return false
}

func checkWebAPIKeyPrecondition(_ context.Context, flags *rootFlags, _ *cobra.Command, _ capabilityEntry) (bool, string, error) {
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return false, "", configErr(err)
	}
	if cfg == nil || strings.TrimSpace(cfg.AuthHeader()) == "" {
		if demoActive() {
			return false, "demo mode (ZOTIO_DEMO) never uses a Zotero Web API key", nil
		}
		return false, "no Zotero Web API key is configured in config or ZOTERO_API_KEY", nil
	}
	return true, "", nil
}

// liveLocalAPIProbe is localAPIReachable in production. Tests override it to
// report a deterministic refusal or success without binding the fixed desktop
// port 23119: bind-then-close races a real Zotero claiming the port in the
// gap, and binding the port at all fails when Zotero is already running.
var liveLocalAPIProbe func(*client.Client) bool = localAPIReachable

func checkLiveLocalAPIPrecondition(_ context.Context, flags *rootFlags, _ *cobra.Command, _ capabilityEntry) (bool, string, error) {
	if demoActive() {
		return false, "demo mode (ZOTIO_DEMO) never reads Zotero desktop", nil
	}
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return false, "", configErr(err)
	}
	if cfg == nil || !isLocalZoteroAPI(cfg.BaseURL) {
		base := ""
		if cfg != nil {
			base = cliutil.RedactURL(cfg.BaseURL)
		}
		return false, fmt.Sprintf("configured base URL %q is not the Zotero desktop local API", base), nil
	}
	c, err := flags.newClient()
	if err != nil {
		return false, "", err
	}
	if !liveLocalAPIProbe(c) {
		return false, `Zotero desktop local API is not reachable; open Zotero and enable Settings → Advanced → "Allow other applications on this computer to communicate with Zotero"`, nil
	}
	return true, "", nil
}

func checkBetterBibTeXPrecondition(ctx context.Context, _ *rootFlags, _ *cobra.Command, _ capabilityEntry) (bool, string, error) {
	s, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return false, fmt.Sprintf("local store cannot be opened: %v", err), nil
	}
	if s == nil {
		return false, "local store is not synced, so Better BibTeX citation keys cannot be inspected", nil
	}
	defer s.Close()
	return betterBibTeXCitationKeys(ctx, s.DB())
}

// betterBibTeXCitationKeys is the Better BibTeX gate over an already open
// store, so a command that holds the store can run it without a second open.
func betterBibTeXCitationKeys(ctx context.Context, db *store.GuardedDB) (bool, string, error) {
	var citeable int
	var keyed int
	// The Extra probe searches for 'Citation Key:' without a trailing space so
	// that it recognises both spellings a real library holds: Zotero itself
	// pins keys colon-tight ("Citation Key:smith2023") while zotio's importer
	// writes the spaced form, and the spaced form contains the tight label as a
	// substring. Matching only 'Citation Key: ' refused every Zotero-pinned
	// library outright, so `items bibcheck` and `items citekey-conflicts` never
	// reached resolveCiteKey — which has understood both spellings since the
	// parser was unified — for exactly the libraries that needed them.
	//
	// This gate is deliberately a cheaper, more permissive test than
	// resolveCiteKey: a bare label with no key after it counts as keyed here.
	// That is the safe direction. Passing lets the command run and report the
	// item as missing a key, which is the answer the operator asked for;
	// refusing hides the whole library behind an exit-9 that names a cause the
	// operator cannot act on.
	err := db.QueryRowContext(ctx, `
SELECT
	COUNT(*) AS citeable,
	COUNT(CASE WHEN instr(COALESCE(json_extract(data,'$.data.extra'), ''), 'Citation Key:') > 0
		OR COALESCE(json_extract(data,'$.data.citationKey'), '') != '' THEN 1 END) AS keyed
FROM resources
WHERE resource_type='items'
	AND json_extract(data,'$.data.itemType') NOT IN ('attachment','note','annotation')`).Scan(&citeable, &keyed)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, "no citeable items are available for Better BibTeX inspection", nil
		}
		return false, "", err
	}
	if citeable == 0 {
		return false, "the synced store has no citeable items for Better BibTeX inspection", nil
	}
	if keyed == 0 {
		return false, "no Better BibTeX citation keys were found in synced items (neither citationKey fields nor 'Citation Key:' Extra lines)", nil
	}
	return true, "", nil
}

func checkDesktopConnectorPrecondition(ctx context.Context, flags *rootFlags, cmd *cobra.Command, _ capabilityEntry) (bool, string, error) {
	conn, err := flags.newConnector()
	if err != nil {
		return false, err.Error(), nil
	}
	if err := connectorPing(ctx, conn); err != nil {
		detail := fmt.Sprintf("Zotero desktop connector is not reachable: %v", err)
		// import pdf's plan phase probes here too (field-report-2026-08-08
		// finding 8): recognition only exists in Zotero desktop, so name the
		// one alternative that needs no desktop instead of a dead end.
		if commandRegistryPath(cmd) == "import pdf" {
			detail += "; start Zotero desktop, or use 'zotio import doi <DOI>' which needs no desktop"
		}
		return false, detail, nil
	}
	return true, "", nil
}

// checkZoteroFileStoragePrecondition refuses a Web API stored-file upload that
// would silently bypass the operator's configured Zotero file store.
//
// It is scoped to invocations that actually request a stored attachment: the
// mode flag is read from the command so that --attach-mode linked-file, which never
// uploads bytes, is unaffected.
func checkZoteroFileStoragePrecondition(ctx context.Context, flags *rootFlags, cmd *cobra.Command, _ capabilityEntry) (bool, string, error) {
	if !commandRequestsStoredUpload(cmd) {
		return true, "", nil
	}
	// --via connector never touches the Web API file uploader: the bytes go
	// through the running desktop into whatever file store it uses, which is
	// exactly the outcome this precondition exists to protect. Refusing that
	// route would refuse the fix.
	// Ask the same function the command asks, so this waiver cannot outlive the
	// behaviour it is waived for. commandRequestsStoredUpload above has already
	// established the stored mode.
	if usesConnectorReparentRoute("stored", flags) {
		return true, "", nil
	}
	// Only `attachments add` declares this precondition, and it always targets
	// an item that is already in the library.
	detail := storedUploadRefusal(ctx, flags, storedUploadToExistingItem)
	if detail == "" {
		return true, "", nil
	}
	return false, detail, nil
}

// commandRequestsStoredUpload reports whether this invocation asked for a
// stored attachment. Commands carrying no mode flag are treated as requesting
// one, since they would not declare the precondition otherwise.
func commandRequestsStoredUpload(cmd *cobra.Command) bool {
	if cmd == nil {
		return true
	}
	// attachments add still accepts the deprecated --mode for --attach-mode,
	// and this precondition runs before the command maps one onto the other.
	if f := cmd.Flags().Lookup("mode"); f != nil && f.Changed {
		return strings.TrimSpace(f.Value.String()) == "stored"
	}
	if f := cmd.Flags().Lookup("attach-mode"); f != nil {
		return strings.TrimSpace(f.Value.String()) == "stored"
	}
	return true
}

// ItemsMirrorReady reports whether the store holds the result of a completed
// items sync. A cached live read also creates rows, and counts over those
// describe only a part of the library.
func ItemsMirrorReady(ctx context.Context, db *store.Store) (bool, error) {
	ready, _, err := importItemsMirrorReady(ctx, db)
	return ready, err
}
