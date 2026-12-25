// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Guided first-run initializer composed from existing doctor/auth/sync/health seams.

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"zotio/internal/config"
	"zotio/internal/store"
)

const (
	initStepLocalAPI = "local_api"
	initStepAPIKey   = "api_key"
	initStepSync     = "sync"
	initStepUpdates  = "updates"
	initStepHealth   = "health"

	initLocalAPIRemediation = "open Zotero → Settings → Advanced → 'Allow other applications…'"
)

// initSyncConsentRemediation is the advice for a first sync that did not run,
// for the library init targets.
func initSyncConsentRemediation(flags *rootFlags) string {
	return "rerun " + libraryScopedCommand(flags, "zotio init --yes") + " to approve the first sync, or run " + libraryScopedCommand(flags, "zotio sync")
}

type initStepReport struct {
	Step        string `json:"step"`
	OK          bool   `json:"ok"`
	Status      string `json:"status,omitempty"`
	Remediation string `json:"remediation,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type initSyncResourceReport struct {
	Resource string `json:"resource"`
	Count    int    `json:"count"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
}

type initReport struct {
	OK                bool                     `json:"ok"`
	Steps             []initStepReport         `json:"steps"`
	Sync              []initSyncResourceReport `json:"sync,omitempty"`
	HealthVerdict     string                   `json:"health_verdict,omitempty"`
	SuggestedCommands []string                 `json:"suggested_commands,omitempty"`
}

func newInitCmd(flags *rootFlags) *cobra.Command {
	var launch bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Guided first-run setup using doctor, auth, sync, and health checks",
		Long: `Guided first-run setup for Zotero automation.

Checks the local Zotero API, stores an API key when one is provided interactively,
offers the first local sync when the store is missing or empty, finishes with the quick
library-health preset, and offers an opt-in daily check for public zotio releases.
The check sends only a GitHub releases request and no identifying payload.
Without a terminal prompt (--no-input or --agent), the first sync runs only with --yes.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"mcp:read-only": "false", "zotio:preflight": "skip"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if flags.dryRun {
				return usageErr(fmt.Errorf("init cannot preview: --dry-run is not supported (it writes config, credentials, and the local store as it goes)"))
			}
			report, exitErr := runInit(cmd, flags, launch)
			if renderErr := renderInitReport(cmd, flags, report); renderErr != nil {
				return renderErr
			}
			return exitErr
		},
	}
	cmd.Flags().BoolVar(&launch, "launch", false, "Launch Zotero and wait for the local API when it is not reachable")
	return cmd
}

// Orchestrate first-run setup through existing local API, auth, sync, and health seams.
func runInit(cmd *cobra.Command, flags *rootFlags, launch bool) (initReport, error) {
	report := initReport{
		OK: true,
		SuggestedCommands: []string{
			libraryScopedCommand(flags, `zotio which "<goal>"`),
			libraryScopedCommand(flags, "zotio library health --for citation"),
			libraryScopedCommand(flags, "zotio search '<term>' --data-source local"),
		},
	}
	setupRequired := false
	// One reader for every prompt: separate bufio.Readers on the same stdin
	// would each buffer ahead and swallow the answers meant for later prompts.
	in := bufio.NewReader(cmd.InOrStdin())

	cfg, err := config.Load(flags.configPath)
	if err != nil {
		report.OK = false
		report.Steps = append(report.Steps, initStepReport{Step: "config", OK: false, Status: "error", Detail: err.Error()})
		return report, configErr(err)
	}
	// Setup is for the real library: refuse before it asks for a key that a
	// demo config cannot store, or syncs the desktop library into demo.db.
	if demoActive() {
		report.OK = false
		report.Steps = append(report.Steps, initStepReport{Step: "config", OK: false, Status: "demo_mode", Detail: config.ErrDemoConfig.Error()})
		return report, configErr(config.ErrDemoConfig)
	}

	if cfg.Updates == nil && !flags.noInput && !flags.agent && !flags.quiet && cfg.Path != "" {
		updatesOK, updatesStep := runInitUpdateCheckStep(cmd, in, cfg)
		report.Steps = append(report.Steps, updatesStep)
		if err := initInterrupted(cmd, &report); err != nil {
			return report, err
		}
		if !updatesOK {
			report.OK = false
			return report, configErr(fmt.Errorf("zotio init: %s", updatesStep.Detail))
		}
	}
	localOK, localStep := runInitLocalAPIStep(cmd, flags, launch)
	report.Steps = append(report.Steps, localStep)
	if err := initInterrupted(cmd, &report); err != nil {
		return report, err
	}
	if !localOK {
		setupRequired = true
	}

	keyOK, keyStep := runInitAPIKeyStep(cmd, flags, in, cfg)
	report.Steps = append(report.Steps, keyStep)
	if err := initInterrupted(cmd, &report); err != nil {
		return report, err
	}
	if !keyOK {
		setupRequired = true
	}

	syncOK, syncStep, syncResources, syncErr := runInitSyncStep(cmd, flags, in, localOK)
	report.Steps = append(report.Steps, syncStep)
	report.Sync = syncResources
	if err := initInterrupted(cmd, &report); err != nil {
		return report, err
	}
	if syncErr != nil {
		report.OK = false
		return report, syncErr
	}
	if !syncOK {
		setupRequired = true
	}

	healthOK, healthStep, verdict, healthErr := runInitHealthStep(cmd, flags)
	report.Steps = append(report.Steps, healthStep)
	report.HealthVerdict = verdict
	if healthErr != nil {
		report.OK = false
		return report, healthErr
	}
	if !healthOK {
		setupRequired = true
	}

	if setupRequired {
		report.OK = false
		return report, preconditionErr(fmt.Errorf("zotio init: setup required; follow the remediation in the step report"))
	}
	report.OK = true
	return report, nil
}

// initInterrupted reports a Ctrl-C that ended the last step, whose own error
// would name the wrong cause.
func initInterrupted(cmd *cobra.Command, report *initReport) error {
	err := commandContext(cmd).Err()
	if err == nil {
		return nil
	}
	report.OK = false
	return fmt.Errorf("zotio init interrupted: %w", err)
}

func runInitUpdateCheckStep(cmd *cobra.Command, in *bufio.Reader, cfg *config.Config) (bool, initStepReport) {
	const question = "Check for zotio updates once a day? Queries GitHub releases only; nothing else is sent. [Y/n]: "

	yes, answered, err := promptInitYesNo(cmd, in, question)
	switch {
	case err != nil:
		return false, initStepReport{Step: initStepUpdates, OK: false, Status: "read_error", Detail: err.Error()}
	case !answered:
		return true, initStepReport{Step: initStepUpdates, OK: true, Status: "skipped"}
	case !yes:
		return true, initStepReport{Step: initStepUpdates, OK: true, Status: "disabled"}
	}
	if err := cfg.SetUpdateChecksEnabled(true); err != nil {
		return false, initStepReport{Step: initStepUpdates, OK: false, Status: "save_error", Detail: err.Error()}
	}
	return true, initStepReport{Step: initStepUpdates, OK: true, Status: "enabled"}
}

// initPromptWriter keeps questions out of the JSON report on stdout.
func initPromptWriter(cmd *cobra.Command) io.Writer {
	if asJSON, err := cmd.Flags().GetBool("json"); err == nil && asJSON {
		return cmd.ErrOrStderr()
	}
	return cmd.OutOrStdout()
}

// Ask a [Y/n] question until the answer parses and report (yes, answered).
// An empty line means yes; end of input before any answer reports answered=false.
func promptInitYesNo(cmd *cobra.Command, in *bufio.Reader, question string) (bool, bool, error) {
	for {
		fmt.Fprint(initPromptWriter(cmd), question)
		answer, err := readPrompt(commandContext(cmd), func() (string, error) { return in.ReadString('\n') })
		if err != nil && !errors.Is(err, io.EOF) {
			return false, false, err
		}
		if errors.Is(err, io.EOF) && answer == "" {
			return false, false, nil
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return true, true, nil
		case "n", "no":
			return false, true, nil
		default:
			fmt.Fprintln(initPromptWriter(cmd), "Please answer yes or no.")
		}
	}
}

// readPrompt runs a blocking terminal read and stops waiting when ctx ends.
// The CLI captures Ctrl-C to cancel ctx, so a plain read would ignore it, and
// the next Enter would answer the prompt and save a setting. The abandoned read
// ends with the process.
func readPrompt(ctx context.Context, read func() (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err // Never start a read that turns the echo off.
	}
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		text, err := read()
		done <- result{text, err}
	}()
	select {
	case res := <-done:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return res.text, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Reuse doctor's local API reachability check and ensure-live launch primitive.
func runInitLocalAPIStep(cmd *cobra.Command, flags *rootFlags, launch bool) (bool, initStepReport) {
	c, err := flags.newClient()
	if err != nil {
		return false, initStepReport{Step: initStepLocalAPI, OK: false, Status: "client_error", Remediation: initLocalAPIRemediation, Detail: err.Error()}
	}
	if localAPIReachable(c) {
		return true, initStepReport{Step: initStepLocalAPI, OK: true, Status: "reachable"}
	}
	if launch {
		if err := runEnsureLiveForInit(cmd, flags); err != nil {
			return false, initStepReport{Step: initStepLocalAPI, OK: false, Status: "unreachable", Remediation: initLocalAPIRemediation, Detail: err.Error()}
		}
		if localAPIReachable(c) {
			return true, initStepReport{Step: initStepLocalAPI, OK: true, Status: "reachable_after_launch"}
		}
	}
	return false, initStepReport{Step: initStepLocalAPI, OK: false, Status: "unreachable", Remediation: initLocalAPIRemediation}
}

// Call ensureLive without letting its standalone renderer corrupt init's single report.
func runEnsureLiveForInit(cmd *cobra.Command, flags *rootFlags) error {
	quietFlags := *flags
	quietFlags.asJSON = false
	quietCmd := &cobra.Command{Use: "doctor --ensure-live"}
	quietCmd.SetContext(cmd.Context())
	quietCmd.SetOut(io.Discard)
	quietCmd.SetErr(io.Discard)
	return ensureLive(quietCmd, &quietFlags, true)
}

// Store prompted API keys through the same Config.SaveCredential path as auth set-token.
func runInitAPIKeyStep(cmd *cobra.Command, flags *rootFlags, in *bufio.Reader, cfg *config.Config) (bool, initStepReport) {
	if cfg.AuthHeader() != "" {
		return true, initStepReport{Step: initStepAPIKey, OK: true, Status: "configured"}
	}
	remediation := "create a Zotero API key at https://www.zotero.org/settings/keys, then run: printf %s \"$ZOTERO_API_KEY\" | zotio auth set-token --stdin"
	if flags.noInput || flags.agent || flags.quiet {
		return false, initStepReport{Step: initStepAPIKey, OK: false, Status: "missing", Remediation: remediation}
	}

	out := initPromptWriter(cmd)
	fmt.Fprintln(out, "Zotero reads work through the local API without a key; writes need a Zotero Web API key.")
	fmt.Fprintln(out, "Create one at https://www.zotero.org/settings/keys and paste it here.")
	fmt.Fprint(out, "API key: ")
	token, err := readInitSecret(cmd, in)
	if err != nil {
		return false, initStepReport{Step: initStepAPIKey, OK: false, Status: "read_error", Remediation: remediation, Detail: err.Error()}
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false, initStepReport{Step: initStepAPIKey, OK: false, Status: "missing", Remediation: remediation}
	}
	if err := cfg.SaveCredential(token); err != nil {
		return false, initStepReport{Step: initStepAPIKey, OK: false, Status: "save_error", Remediation: remediation, Detail: err.Error()}
	}
	return true, initStepReport{Step: initStepAPIKey, OK: true, Status: "saved"}
}

// Read one secret line with terminal echo off when stdin is a terminal, so a
// pasted API key never lands on screen or in scrollback. Piped input is read
// as a plain line.
func readInitSecret(cmd *cobra.Command, in *bufio.Reader) (string, error) {
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		state, stateErr := term.GetState(int(f.Fd()))
		secret, err := readPrompt(commandContext(cmd), func() (string, error) {
			secret, err := term.ReadPassword(int(f.Fd()))
			return string(secret), err
		})
		if commandContext(cmd).Err() != nil && stateErr == nil {
			// The abandoned read never turns the echo back on.
			_ = term.Restore(int(f.Fd()), state)
		}
		fmt.Fprintln(initPromptWriter(cmd))
		return secret, err
	}
	line, err := readPrompt(commandContext(cmd), func() (string, error) { return in.ReadString('\n') })
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return line, err
}

// Detect empty local stores and, with consent, run the syncResource core path for first syncs.
func runInitSyncStep(cmd *cobra.Command, flags *rootFlags, in *bufio.Reader, localAPIOK bool) (bool, initStepReport, []initSyncResourceReport, error) {
	empty, err := localStoreNeedsFirstSync(cmd, "zotio")
	if err != nil {
		return false, initStepReport{Step: initStepSync, OK: false, Status: "store_error", Detail: err.Error()}, nil, nil
	}
	if !empty {
		return true, initStepReport{Step: initStepSync, OK: true, Status: "local_store_ready"}, nil, nil
	}
	if !localAPIOK {
		return false, initStepReport{Step: initStepSync, OK: false, Status: "blocked", Remediation: initLocalAPIRemediation}, nil, nil
	}
	if !flags.yes {
		// Non-interactive is not approval: without a prompt, only --yes runs the sync.
		if flags.noInput || flags.agent || flags.quiet {
			return false, initStepReport{Step: initStepSync, OK: false, Status: "consent_required", Remediation: initSyncConsentRemediation(flags)}, nil, nil
		}
		yes, _, err := promptInitYesNo(cmd, in, "Run the first sync now? Copies your Zotero library into the local store. [Y/n]: ")
		if err != nil {
			return false, initStepReport{Step: initStepSync, OK: false, Status: "read_error", Remediation: initSyncConsentRemediation(flags), Detail: err.Error()}, nil, nil
		}
		if !yes {
			return false, initStepReport{Step: initStepSync, OK: false, Status: "declined", Remediation: initSyncConsentRemediation(flags)}, nil, nil
		}
	}

	resources, syncErr := runInitialSync(cmd, flags)
	if ExitCode(syncErr) == 9 {
		return false, initStepReport{Step: initStepSync, OK: false, Status: "failed", Remediation: "follow the reported instruction, then rerun " + libraryScopedCommand(flags, "zotio init"), Detail: syncErr.Error()}, resources, syncErr
	}
	if syncErr != nil {
		return false, initStepReport{Step: initStepSync, OK: false, Status: "failed", Remediation: "rerun " + libraryScopedCommand(flags, "zotio sync") + " after fixing the reported API error", Detail: syncErr.Error()}, resources, apiErr(syncErr)
	}
	return true, initStepReport{Step: initStepSync, OK: true, Status: "synced"}, resources, nil
}

// Consider a missing DB or an unfinished first items sync as needing the first sync.
func localStoreNeedsFirstSync(cmd *cobra.Command, cliName string) (bool, error) {
	rawDB, err := openStoreForRead(cmd.Context(), cliName)
	if err != nil {
		return false, err
	}
	if rawDB == nil {
		return true, nil
	}
	defer rawDB.Close()
	// Rows alone prove nothing: a first pass that was killed or hit its page
	// cap leaves a partial items table behind. Only a completed items pass
	// (cleared cursor, or a cursor over an earlier completed pass) is ready.
	ready, _, err := importItemsMirrorReady(cmd.Context(), rawDB)
	if err != nil {
		return false, err
	}
	return !ready, nil
}

// Reuse syncResource/defaultSyncResources while forcing progress away from JSON stdout.
func runInitialSync(cmd *cobra.Command, flags *rootFlags) ([]initSyncResourceReport, error) {
	c, err := flags.newClient()
	if err != nil {
		return nil, err
	}
	c.NoCache = true
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		return nil, err
	}
	db, err := store.OpenWithContext(cmd.Context(), dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening local database: %w", err)
	}
	defer db.Close()

	resources := defaultSyncResources()
	reports := make([]initSyncResourceReport, 0, len(resources))
	started := time.Now()
	fmt.Fprintf(cmd.ErrOrStderr(), "Running first sync of %d resources into %s...\n", len(resources), dbPath)
	savedHumanFriendly := humanFriendly
	humanFriendly = true
	defer func() { humanFriendly = savedHumanFriendly }()

	var failures []string
	for _, resource := range resources {
		// The first sync mirrors the whole library, so it takes no page cap: a
		// cap would stop a large library partway and report it as synced.
		res := syncResource(cmd.Context(), c, db, resource, 0, false, 0, true)
		r := initSyncResourceReport{Resource: res.Resource, Count: res.Count, Status: "ok"}
		switch {
		case res.Err != nil:
			r.Status = "error"
			r.Error = res.Err.Error()
			failures = append(failures, fmt.Sprintf("%s: %v", resource, res.Err))
		case res.Incomplete != "":
			r.Status = "incomplete"
			r.Error = res.Incomplete
			failures = append(failures, fmt.Sprintf("%s: stopped early: %s", resource, res.Incomplete))
		case res.Warn != nil:
			r.Status = "warning"
			r.Error = res.Warn.Error()
			// A refused items read is no finished setup: the desktop answers
			// 403 to everything while its local API is turned off.
			if resource == "items" {
				failures = append(failures, fmt.Sprintf("%s: %v", resource, res.Warn))
			}
		}
		reports = append(reports, r)
		fmt.Fprintf(cmd.ErrOrStderr(), "  %s: %d synced (%s)\n", resource, res.Count, r.Status)
		// A precondition, such as a mirror of another library, would refuse
		// every later resource too, and keeps its exit code and remedy.
		if ExitCode(res.Err) == 9 {
			return reports, res.Err
		}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "First sync finished in %.1fs.\n", time.Since(started).Seconds())
	if len(failures) > 0 {
		return reports, fmt.Errorf("%d resource(s) failed to sync: %s", len(failures), strings.Join(failures, "; "))
	}
	return reports, nil
}

// Run the library health quick preset in-process and reduce it to a first-run verdict.
func runInitHealthStep(cmd *cobra.Command, flags *rootFlags) (bool, initStepReport, string, error) {
	rawDB, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return false, initStepReport{Step: initStepHealth, OK: false, Status: "store_error", Detail: err.Error()}, "", nil
	}
	if rawDB == nil {
		return false, initStepReport{Step: initStepHealth, OK: false, Status: "not_synced", Remediation: "run " + libraryScopedCommand(flags, "zotio sync") + " first"}, "", nil
	}
	defer rawDB.Close()
	db := localQueryStore{rawDB}

	var syncedAt *time.Time
	if _, lastSynced, _, e := db.GetSyncState("items"); e == nil && !lastSynced.IsZero() {
		ls := lastSynced
		syncedAt = &ls
	}
	healthCtx := &healthContext{
		src:         FindingSource{Kind: "local", SyncedAt: syncedAt},
		preset:      "quick",
		flags:       flags,
		verifyFiles: false,
	}
	report, err := assembleHealthReport(cmd.Context(), db, healthCtx, "quick", healthPresets["quick"], healthPresetFailOn["quick"], scopeResult{All: true, Expr: "library"})
	if err != nil {
		return false, initStepReport{Step: initStepHealth, OK: false, Status: "failed", Detail: err.Error()}, "", nil
	}
	verdict := initHealthVerdict(report)
	// The verdict travels once, in initReport.HealthVerdict; the step only records that it ran.
	return true, initStepReport{Step: initStepHealth, OK: true, Status: "checked"}, verdict, nil
}

// Keep init's finale to the requested one-line health verdict.
func initHealthVerdict(report healthReport) string {
	if report.Summary.Total == 0 {
		if len(report.Skipped) > 0 {
			return fmt.Sprintf("quick health: no findings (%d check(s) skipped)", len(report.Skipped))
		}
		return "quick health: no findings"
	}
	parts := make([]string, 0, 3)
	if report.Summary.Critical > 0 {
		parts = append(parts, fmt.Sprintf("%d critical", report.Summary.Critical))
	}
	if report.Summary.High > 0 {
		parts = append(parts, fmt.Sprintf("%d high", report.Summary.High))
	}
	if report.Summary.Info > 0 {
		parts = append(parts, fmt.Sprintf("%d info", report.Summary.Info))
	}
	return fmt.Sprintf("quick health: %d finding(s): %s", report.Summary.Total, strings.Join(parts, ", "))
}

// Render either a machine step report or the guided human checklist.
func renderInitReport(cmd *cobra.Command, flags *rootFlags, report initReport) error {
	if flags.asJSON || flags.agent {
		return printChangeResult(cmd.OutOrStdout(), report, flags)
	}
	out := cmd.OutOrStdout()
	for _, step := range report.Steps {
		marker := green("OK")
		if !step.OK {
			marker = yellow("SETUP")
		}
		fmt.Fprintf(out, "%s %s: %s\n", marker, step.Step, step.Status)
		if step.Remediation != "" {
			fmt.Fprintf(out, "  fix: %s\n", step.Remediation)
		}
		if step.Detail != "" {
			fmt.Fprintf(out, "  detail: %s\n", step.Detail)
		}
	}
	if report.HealthVerdict != "" {
		fmt.Fprintf(out, "%s\n", report.HealthVerdict)
	}
	fmt.Fprintln(out, "Next commands:")
	for _, command := range report.SuggestedCommands {
		fmt.Fprintf(out, "  %s\n", command)
	}
	return nil
}
