// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

func newWatchCmd(flags *rootFlags) *cobra.Command {
	var interval time.Duration
	var once bool
	var health bool
	var healthFor string
	var healthWebhook string
	var healthCheckRetractions bool
	var healthScope string
	var healthCheckPreprints bool
	var healthPreprintRecheck string
	var workflowPath string
	var workflowOnChange bool
	cmd := &cobra.Command{
		Use:         "watch [resource...]",
		Short:       "Keep the local store fresh with periodic incremental syncs",
		Annotations: map[string]string{"zotio:method": "GET", "zotio:preflight": "skip"},
		Long: `Watch keeps the local store fresh by running incremental sync cycles on

a configurable interval. It starts with an immediate sync, logs one concise
status line per cycle to stderr, and exits gracefully on SIGINT or SIGTERM.

Each resource argument takes a name that sync --resources accepts, such as
items or collections; with none, watch syncs the default set. An unknown name
exits 2 before the first cycle.

When --workflow <spec.json> is set, watch runs the workflow after every
successful sync cycle. It previews unless this watch invocation carries --yes.
Destructive steps also require --allow-destructive on this watch invocation.
A failed applied run leaves its checkpoint: subsequent applied triggers refuse
until it is resumed or deleted with zotio workflow run <spec> --yes --resume.
Global flags that zotio workflow run refuses are refused here too, except
--timeout and --rate-limit, which apply to watch's own requests and not to the
steps, and --data-source with --health-scope.

Add --workflow-on-change to run the workflow only after a cycle that changed
the mirror: a row stored, rewritten with different content, or reaped because
its object no longer exists upstream. Changes to the watched resources that
another zotio process synced since the last cycle count too. The first cycle of
a workflow has no earlier cycle to compare with, so it counts only its own
changes. An unchanged cycle logs that it skipped the workflow. A cycle whose sync failed, or in which any resource failed, never
runs it; its changes wait for the next complete cycle, even when that cycle
is a later watch process or --once run: the wait is recorded beside the local
mirror and cleared only when the workflow runs.

Add --health-check-preprints to --health to watch the arXiv preprints in the
library for a published record. Each cycle looks up the preprints whose last
answer is older than --health-preprint-recheck (default 7d), a bounded number
per cycle, and reports a new preprint_published finding through the same drift
output and --health-webhook as the other health checks. Answers are cached in
the zotio state directory, so an unpublished preprint is not looked up again
inside the horizon and a published one is kept. A failed lookup is logged as a
skip and never clears an existing finding. Act on a finding with zotio items
preprint-check fix.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if flags.dryRun {
				return usageErr(fmt.Errorf("watch cannot preview: --dry-run is not supported (each cycle syncs the local mirror)"))
			}
			if interval < 10*time.Second {
				return usageErr(fmt.Errorf("--interval must be at least 10s"))
			}
			// Reject an unknown resource name once, before any cycle runs:
			// watch forwards these to sync every interval.
			if err := validateSyncResources(args); err != nil {
				return err
			}
			if workflowOnChange && workflowPath == "" {
				return usageErr(fmt.Errorf("--workflow-on-change requires --workflow"))
			}
			if workflowPath != "" {
				if _, err := readWorkflowRunSpec(workflowPath); err != nil {
					return err
				}
			}

			healthMonitor, err := newWatchHealthMonitorWithContext(cmd.Context(), flags, health, healthFor, healthWebhook)
			if err != nil {
				return err
			}
			if !health && (cmd.Flags().Changed("health-for") || cmd.Flags().Changed("health-webhook")) {
				return usageErr(fmt.Errorf("--health-for and --health-webhook require --health"))
			}
			if !health && healthCheckRetractions {
				return usageErr(fmt.Errorf("--health-check-retractions requires --health"))
			}
			if !health && cmd.Flags().Changed("health-scope") {
				return usageErr(fmt.Errorf("--health-scope requires --health"))
			}
			if !health && healthCheckPreprints {
				return usageErr(fmt.Errorf("--health-check-preprints requires --health"))
			}
			if !healthCheckPreprints && cmd.Flags().Changed("health-preprint-recheck") {
				return usageErr(fmt.Errorf("--health-preprint-recheck requires --health-check-preprints"))
			}
			if err := healthMonitor.setScope(healthScope); err != nil {
				return err
			}
			healthMonitor.enableRetractionCheck(healthCheckRetractions)
			if healthCheckPreprints {
				recheck, err := parseWatchPreprintRecheck(healthPreprintRecheck)
				if err != nil {
					return err
				}
				if err := healthMonitor.enablePreprintCheck(true, recheck); err != nil {
					return err
				}
			}

			// Isolate each watch tick by constructing a fresh sync command, matching
			// the one-shot CLI path while keeping watch-mode cancellation and logging
			// local to this wrapper.
			//
			// pending holds mirror changes no workflow has handled yet. A cycle that
			// fails after storing rows still adds them, so the next complete cycle
			// runs the workflow even when it finds nothing new itself. Under
			// --workflow-on-change it is also persisted (watch_workflow_owed.go), so
			// a --once run or a restart inherits it instead of reading "library
			// unchanged".
			var owedPath string
			watched := args
			if len(watched) == 0 {
				watched = defaultSyncResources()
			}
			watched = syncChangeResources(watched)
			if workflowOnChange {
				var pathErr error
				if owedPath, pathErr = watchWorkflowOwedPath(workflowPath); pathErr != nil {
					return pathErr
				}
				if err := refuseLegacyGroupWatch(cmd, flags, workflowPath, owedPath); err != nil {
					return err
				}
			}
			// cycle runs under the installation writer lock. It sets synced when
			// its sync succeeded, which makes the health step due.
			cycle := func(ctx context.Context, synced *time.Time) error {
				var pending watchWorkflowOwed
				if workflowOnChange {
					// Another watcher can publish or clear this marker while we
					// sleep. Read it only after acquiring this cycle's lock.
					var loadErr error
					pending, loadErr = loadWatchWorkflowOwed(owedPath)
					if loadErr != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "[watch] workflow marker unusable, treating the workflow as owed: %v\n", loadErr)
					}
					// A previous process may have finished the workflow and died
					// before clearing the marker. Settle that before this
					// cycle adds changes the finished run never saw.
					if pending.RunID != "" {
						done, doneErr := workflowRunCompleted(workflowPath, pending.RunID, flags.configPath)
						if doneErr != nil {
							return fmt.Errorf("checking the previous workflow run %s: %w", pending.RunID, doneErr)
						}
						if done {
							completedRunID := pending.RunID
							if err := acknowledgeWatchWorkflowRun(cmd, flags, workflowPath, owedPath, completedRunID, pending.cleared()); err != nil {
								return fmt.Errorf("clearing the workflow marker of completed run %s: %w", completedRunID, err)
							}
							pending = pending.cleared()
							fmt.Fprintf(watchStatus(cmd, flags), "[watch] workflow run %s had already completed; its marker is cleared without running it again\n", completedRunID)
						} else if err := refuseIncompleteWorkflowRun(workflowPath, pending.RunID); err != nil {
							return err
						}
					}
					if pending.Unknown {
						fmt.Fprintf(watchStatus(cmd, flags), "[watch] a previous watch stopped before its changes ran the workflow; it runs after the next complete cycle\n")
					}
				}
				var summary *syncChangeSummary
				if workflowOnChange {
					summary = &syncChangeSummary{}
					marks, err := readSyncChangeMarks(ctx)
					if err != nil {
						return err
					}
					pending.observe(marks, watched)
					// Recorded before the sync can commit a row, so a kill inside
					// the cycle still leaves the obligation behind.
					if err := saveWatchWorkflowOwed(cmd, flags, owedPath, pending, true); err != nil {
						return fmt.Errorf("recording the workflow marker before the cycle: %w", err)
					}
				}
				syncCmd := newSyncCmdWithSummary(flags, summary)
				syncCmd.SilenceErrors, syncCmd.SilenceUsage = true, true
				syncCmd.SetArgs(watchSyncArgs(args))
				syncCmd.SetOut(cmd.OutOrStdout())
				syncCmd.SetErr(cmd.ErrOrStderr())
				err := syncCmd.ExecuteContext(ctx)
				now := time.Now().UTC()
				if summary != nil {
					pending.add(summary)
					// The summary counts this cycle's own sync, so its marks
					// are seen. Without a reading they count as another
					// process's: an extra run, never a lost one.
					if marks, marksErr := readSyncChangeMarks(context.WithoutCancel(ctx)); marksErr != nil {
						err = errors.Join(err, marksErr)
					} else {
						pending.Seen = marks
					}
					if saveErr := saveWatchWorkflowOwed(cmd, flags, owedPath, pending, false); saveErr != nil {
						err = errors.Join(err, fmt.Errorf("recording the workflow marker: %w", saveErr))
					}
				}
				if err != nil {
					return err
				}
				*synced = now
				if workflowPath != "" {
					if reason := watchWorkflowSkipReason(summary, pending); reason != "" {
						// An incomplete sync is a warning, not a status.
						out := watchStatus(cmd, flags)
						if summary != nil && !summary.Complete {
							out = cmd.ErrOrStderr()
						}
						fmt.Fprintf(out, "[watch] %s workflow skipped: %s\n", now.Format(time.RFC3339), reason)
					} else {
						if summary != nil {
							fmt.Fprintf(watchStatus(cmd, flags), "[watch] %s library changed: %s\n",
								now.Format(time.RFC3339), pending.describe())
						}
						// Never start a run after a stop: it would only leave
						// a checkpoint behind.
						if err := ctx.Err(); err != nil {
							return err
						}
						// Record the run ID before the run so a crash after the
						// workflow completed finds it again at the next cycle.
						if owedPath != "" && pending.RunID == "" {
							pending.RunID = mutation.NewRunID(now)
							if saveErr := saveWatchWorkflowOwed(cmd, flags, owedPath, pending, false); saveErr != nil {
								return fmt.Errorf("recording the workflow run before it starts: %w", saveErr)
							}
						}
						runID := pending.RunID
						if werr := runTriggeredWorkflowE(ctx, cmd, "watch", workflowPath, workflowRunInvocation{
							Yes:              flags.yes,
							AllowDestructive: flags.allowDestructive,
							Agent:            flags.agent,
							NoInput:          flags.noInput,
							Group:            flags.group,
							GroupFromBase:    flags.groupFromBase,
							Config:           flags.configPath,
							MaxChanges:       workflowRunMaxChanges(flags),
							RunID:            runID,
						}); werr != nil {
							return fmt.Errorf("triggered workflow failed: %w", werr)
						}
						if owedPath != "" {
							// The lock is still held, so marks that moved during
							// the run are the workflow's own syncs. They must not
							// start it again.
							if marks, marksErr := readSyncChangeMarks(context.WithoutCancel(ctx)); marksErr != nil {
								fmt.Fprintf(cmd.ErrOrStderr(), "[watch] warning: a sync step of the workflow may run it once more: %v\n", marksErr)
							} else {
								pending.Seen = marks
							}
							if ackErr := acknowledgeWatchWorkflowRun(cmd, flags, workflowPath, owedPath, runID, pending.cleared()); ackErr != nil {
								return fmt.Errorf("clearing the workflow marker (the next cycle finds the completed run and clears it without running it again): %w", ackErr)
							}
						}
					}
				}
				return nil
			}
			runCycle := func(ctx context.Context) error {
				previous := cmd.Context()
				cmd.SetContext(ctx)
				defer cmd.SetContext(previous)
				var synced time.Time
				err := withInstallationWriterLock(cmd, flags, "watch cycle", func() error {
					return cycle(cmd.Context(), &synced)
				})
				// The health step runs after the lock is released: its provider
				// lookups can take many minutes, and other writers must not wait
				// for them. It takes the lock itself to save state.
				if !synced.IsZero() {
					healthMonitor.run(ctx, cmd, synced)
					if err == nil && once && healthMonitor.enabled {
						err = ctx.Err()
					}
					if err == nil {
						fmt.Fprintf(watchStatus(cmd, flags), "[watch] %s cycle complete\n", synced.Format(time.RFC3339))
					}
				}
				// A follow watcher told to stop did not fail; a --once run
				// that was stopped did not do its work.
				if err != nil && (once || !stoppedByCancel(ctx, err)) {
					fmt.Fprintf(cmd.ErrOrStderr(), "[watch] %s cycle error: %s\n", time.Now().UTC().Format(time.RFC3339), sanitizeErrorForTerminal(err.Error()))
				}
				return err
			}

			if once {
				return withCancelCause(cmd.Context(), runCycle(cmd.Context()))
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()

			// lastCycleErr is the failure of the last cycle that ran to its
			// own end: a cycle cut off by the stop says nothing about it.
			var lastCycleErr error
			follow := func() {
				if err := runCycle(ctx); !stoppedByCancel(ctx, err) {
					lastCycleErr = err
				}
			}
			follow()

			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					if lastCycleErr != nil {
						return fmt.Errorf("watch stopped after a failed sync cycle: %w", lastCycleErr)
					}
					if !errors.Is(ctx.Err(), context.Canceled) {
						return ctx.Err()
					}
					fmt.Fprintln(watchStatus(cmd, flags), "\nShutting down gracefully...")
					return nil
				case <-ticker.C:
					if ctx.Err() != nil {
						continue
					}
					follow()
					if lastCycleErr != nil {
						// A failed cycle can outlast the interval. Discard
						// any queued tick instead of retrying immediately.
						ticker.Reset(interval)
					}
				}
			}
		},
	}

	cmd.Flags().DurationVar(&interval, "interval", 5*time.Minute, "Sync interval")
	cmd.Flags().BoolVar(&once, "once", false, "Run one sync cycle and exit")
	cmd.Flags().BoolVar(&health, "health", false, "Run quick library health checks after each successful sync")
	cmd.Flags().StringVar(&healthFor, "health-for", "quick", "Health preset for --health: quick, citation, systematic-review, vault, all")
	cmd.Flags().StringVar(&healthWebhook, "health-webhook", "", "POST health drift JSON to this webhook URL")
	cmd.Flags().BoolVar(&healthCheckRetractions, "health-check-retractions", false, "With --health: also run the Crossref retraction check each cycle (same as library health --check-retractions); each DOI is re-checked at most once per 24h")
	cmd.Flags().StringVar(&healthScope, "health-scope", "library", "Health cohort for --health: "+scopeFlagUsageDefaultLibrary+"; resolved each cycle, and findings for items leaving the cohort count as resolved")
	cmd.Flags().BoolVar(&healthCheckPreprints, "health-check-preprints", false, "With --health: also watch arXiv preprints for a published record each cycle (the items preprint-check lookups); a newly published preprint is reported once as a preprint_published finding")
	cmd.Flags().StringVar(&healthPreprintRecheck, "health-preprint-recheck", "", "With --health-check-preprints: how long an unpublished answer is trusted before the preprint is looked up again (default 7d; e.g. 2w or 168h; at least 1h); published answers are kept")
	cmd.Flags().StringVar(&workflowPath, "workflow", "", "Run this workflow after every successful sync; previews unless --yes, and failed applied runs require zotio workflow run <spec> --yes --resume")
	cmd.Flags().BoolVar(&workflowOnChange, "workflow-on-change", false, "With --workflow: run it only after a complete sync cycle that stored, rewrote, or reaped mirror rows, or that follows such a sync by another zotio process; unchanged cycles log a skip")

	return cmd
}

// watchStatus is where watch writes its success status lines: stderr, or
// nowhere under --quiet.
func watchStatus(cmd *cobra.Command, flags *rootFlags) io.Writer {
	if flags.quiet {
		return io.Discard
	}
	return cmd.ErrOrStderr()
}

// stoppedByCancel reports whether err is nothing but the cancellation of ctx:
// what a stop signal does to the work in flight. A failure with another cause,
// alone or joined to a cancellation, is not.
func stoppedByCancel(ctx context.Context, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) && onlyCanceled(err)
}

func onlyCanceled(err error) bool {
	for {
		switch wrapped := err.(type) { //nolint:errorlint // This walks the chain itself; errors.As would skip the joined causes.
		case interface{ Unwrap() []error }:
			for _, e := range wrapped.Unwrap() {
				if !onlyCanceled(e) {
					return false
				}
			}
			return len(wrapped.Unwrap()) > 0
		case interface{ Unwrap() error }:
			if inner := wrapped.Unwrap(); inner != nil {
				err = inner
				continue
			}
		}
		return errors.Is(err, context.Canceled)
	}
}

func watchSyncArgs(args []string) []string {
	if len(args) == 0 {
		return []string{}
	}
	return []string{"--resources", strings.Join(args, ",")}
}

// watchWorkflowSkipReason says why a successful cycle does not run the
// workflow, or returns "" to run it. A nil summary is the default policy:
// run after every successful cycle.
func watchWorkflowSkipReason(summary *syncChangeSummary, pending watchWorkflowOwed) string {
	switch {
	case summary == nil:
		return ""
	case !summary.Complete:
		reason := fmt.Sprintf("sync incomplete (a resource or incremental repair failed); %d upserted and %d deleted row(s) wait for a complete cycle", pending.Upserted, pending.Deleted)
		if pending.External {
			reason += ", as do changes that another zotio process synced"
		}
		return reason
	case !pending.changed():
		return "library unchanged"
	default:
		return ""
	}
}

// acknowledgeWatchWorkflowRun retires run runID in the order
// acknowledgeWorkflowRun documents: its leftover checkpoint, then the owed
// marker (which becomes cleared), then the completion record. A failure to remove the completion record
// is only reported: the run is acknowledged and the leftover record is harmless.
func acknowledgeWatchWorkflowRun(cmd *cobra.Command, flags *rootFlags, specPath, owedPath, runID string, cleared watchWorkflowOwed) error {
	releaseErr, err := acknowledgeWorkflowRun(specPath, runID, flags.configPath, func() error {
		return saveWatchWorkflowOwed(cmd, flags, owedPath, cleared, false)
	})
	if releaseErr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[watch] warning: %v\n", releaseErr)
	}
	return err
}

// runTriggeredWorkflowE runs a workflow and reports its outcome. The caller
// decides whether a failed workflow stops its sync or tail cycle.
func runTriggeredWorkflowE(ctx context.Context, cmd *cobra.Command, source, specPath string, inv workflowRunInvocation) error {
	if inv.RunID != "" {
		inv.OwnerKind = source
	}
	report, err := runWorkflowRunFile(ctx, specPath, inv)
	mode := report.Mode
	if mode == "" {
		mode = workflowRunModePreview
		if inv.Yes && !inv.DryRun {
			mode = workflowRunModeApply
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	status := cmd.ErrOrStderr()
	if commandQuiet(cmd) {
		status = io.Discard
	}
	if errors.Is(err, errWorkflowRunAlreadyCompleted) {
		// The run this trigger asked for had already finished; its interrupted
		// acknowledgement is what is being completed, so the trigger is done.
		fmt.Fprintf(status, "[%s] %s workflow %s already completed run_id=%s; nothing ran again\n", source, now, mode, report.RunID)
		return nil
	}
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[%s] %s workflow %s failed: %v\n", source, now, mode, err)
		return err
	}
	if mode == workflowRunModePreview {
		// This is the only place that shows what the workflow would do.
		plan, err := json.Marshal(triggeredPreviewSteps(report.Steps))
		if err != nil {
			return err
		}
		settled := ""
		if inv.RunID != "" {
			settled = "; the changes that triggered it count as handled"
		}
		fmt.Fprintf(status, "[%s] %s workflow preview ok, nothing was applied (use --yes)%s; steps: %s\n", source, now, settled, plan)
		return nil
	}
	if report.RunID != "" {
		fmt.Fprintf(status, "[%s] %s workflow %s ok run_id=%s\n", source, now, mode, report.RunID)
		return nil
	}
	fmt.Fprintf(status, "[%s] %s workflow %s ok\n", source, now, mode)
	return nil
}

// triggeredPreviewPlanOps bounds the plan of one step in a preview line, which
// watch and tail write on every cycle.
const triggeredPreviewPlanOps = 20

type triggeredPreviewStep struct {
	Index  int           `json:"index"`
	Step   string        `json:"step"`
	Status string        `json:"status"`
	Reason string        `json:"reason,omitempty"`
	Ops    int           `json:"ops,omitempty"`
	Plan   []mutation.Op `json:"plan,omitempty"`
}

// triggeredPreviewSteps drops the arguments and the output of each step: an
// argument can hold a webhook URL or a token, and the line goes to a log.
func triggeredPreviewSteps(steps []workflowRunStepReport) []triggeredPreviewStep {
	out := make([]triggeredPreviewStep, 0, len(steps))
	for _, step := range steps {
		label := step.Name
		if label == "" {
			var words []string
			for _, arg := range step.Args {
				if len(words) == 2 || strings.HasPrefix(arg, "-") {
					break
				}
				words = append(words, arg)
			}
			label = strings.Join(words, " ")
		}
		out = append(out, triggeredPreviewStep{
			Index: step.Index, Step: label, Status: step.Status, Reason: step.Reason,
			Ops: len(step.ops), Plan: step.ops[:min(len(step.ops), triggeredPreviewPlanOps)],
		})
	}
	return out
}
