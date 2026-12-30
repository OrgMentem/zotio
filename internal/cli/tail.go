// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/mutation"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// tailDeletionsUnsupportedOnce keeps the "/deleted is not implemented" notice
// to a single line per process. The condition is a property of the API plane,
// not of any one poll, so repeating it every interval would be pure noise on
// the local API, where it is permanent.
var tailDeletionsUnsupportedOnce sync.Once

const tailWebSetup = "Set base_url or ZOTERO_BASE_URL to your Web API library URL, for example https://api.zotero.org/users/<id>. A Zotero Web API key is required (ZOTERO_API_KEY or zotio auth set-token --stdin)."

func newTailCmd(flags *rootFlags) *cobra.Command {
	var resource string
	var interval time.Duration
	var follow bool
	var workflowPath string
	// dbFlag is the caller's --db override for the store holding the
	// per-resource version cursor; the resolved path never lands back here.
	var dbFlag string

	cmd := &cobra.Command{
		Use:         "tail [resource]",
		Short:       "Stream live changes by polling the API at regular intervals",
		Args:        cobra.MaximumNArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		Long: `Tail streams live data changes by polling the API at configurable intervals.
Events are emitted as NDJSON to stdout for piping to other tools.
Gracefully shuts down on SIGTERM/SIGINT.

When --workflow <spec.json> is set, tail runs the workflow once after a poll
cycle that emits events, and after any poll while an earlier failed or
interrupted run is still owed. It previews unless this tail invocation carries
--yes. Destructive steps also require --allow-destructive on this tail
invocation. A failed applied run leaves its checkpoint: subsequent applied
triggers refuse until it is resumed or deleted with
zotio workflow run <spec> --yes --resume.
Global flags that zotio workflow run refuses are refused here too, except
--timeout and --rate-limit, which apply to tail's own requests and not to the
steps.
The cursor advances once the events are delivered. The events the workflow has
not yet run for are recorded next to the local database first (one record per
API source and workflow spec), so a failed or interrupted trigger is retried on
the next poll, alone and with any newer events, without delivering the earlier
events again. A completed run is recorded before its pending record clears, so
a crash in between settles the record without running the workflow again.

A workflow that reads trigger values (${trigger.json:PATH} or "stdin_trigger")
receives the cycle's events, with upserted, trashed and deleted keys in separate
lists.
It is skipped, with a notice, on the first poll (no stored cursor) and when the
library version went back, which both list
the current records rather than changes, and on a cycle with more than 500
events.

Each page must report a positive Last-Modified-Version. An endpoint without this
header cannot supply this feed. The Zotero desktop reports it, except for a
library that never synced or has not changed since an upgrade to Zotero 10.

Zotero 7 to 9 leave changes they have not uploaded to zotero.org out of a
filtered listing. Against such a desktop, each poll reads the whole listing and
compares it with the last one, recorded next to the local database.
` + tailWebSetup + `

Tail reports deletions only if the configured API serves /deleted. If the API
serves /deleted but the poll cannot read it, tail holds the cursor and retries
that window on the next poll. Upsert and trash events can repeat.

An item that changed and is in the trash is reported as a "trash" event with the
same fields as an upsert. A restore is an upsert, and permanent deletion is a
delete. Each event describes one item: trashing a parent sends no events for its
children. The first poll leaves out items that are already in the trash.
The Zotero desktop can leave trashed items out of its answer; use the Web API to
get trash events.

Note: For APIs with WebSocket or SSE support, a future version will use
native streaming instead of polling.`,
		Example: `  # Tail item changes every 10 seconds
  zotio tail items --interval 10s

  # Tail a specific resource
  zotio tail collections --interval 5s

  # Pipe to jq for filtering
  zotio tail items --interval 30s | jq 'select(.event == "upsert")'`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if flags.dryRun {
				return usageErr(fmt.Errorf("tail cannot preview: --dry-run is not supported (each poll delivers its events and moves the cursor); a workflow previews unless --yes is given"))
			}
			if cmd.Flags().Changed("allow-destructive") && workflowPath == "" {
				return usageErr(fmt.Errorf("--allow-destructive requires --workflow"))
			}
			// --interval feeds time.NewTicker below, which panics on a
			// non-positive duration, so reject it as usage input rather
			// than crash with a Go runtime stack. Same shape as watch's
			// interval check (watch.go); tail keeps no minimum because
			// sub-10s polls are a documented tail use.
			// --follow=false never builds a ticker and never reads the
			// interval, so that mode is left alone.
			if follow && interval <= 0 {
				return usageErr(fmt.Errorf("--interval must be positive"))
			}
			if workflowPath != "" {
				if _, err := readWorkflowRunSpec(workflowPath); err != nil {
					return err
				}
			}

			if len(args) > 0 {
				resource = args[0]
			}
			// JSON help envelope: when called with no resource AND --json,
			// surface the list of known resources so agents can discover
			// what to pass without parsing a usage error message.
			// Envelope: {resources: [...], note}.
			if resource == "" && flags.asJSON {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"resources": tailKnownResources(),
					"note":      "tail requires a resource name; pass one of the listed names",
				}, flags)
			}
			if resource == "" {
				return usageErr(fmt.Errorf("resource name required (e.g., 'tail items')"))
			}

			// Only the resources with a /deleted bucket: any other listing
			// would stream upserts and silently lose its deletions.
			if !slices.Contains(tailKnownResources(), resource) {
				return usageErr(fmt.Errorf("unknown tail resource %q; valid names: %s", resource, strings.Join(tailKnownResources(), ", ")))
			}

			c, err := flags.newClient()
			if err != nil {
				return err
			}
			c.NoCache = true
			if resource == "tags" && isLocalZoteroAPI(c.Plane()) {
				// Desktop tags carry no version, so no poll would ever see one.
				return preconditionErr(fmt.Errorf("tail tags: %w. %s", errTailVersionUnavailable, tailWebSetup))
			}

			// The change-feed endpoint (items -> /items, etc.).
			path, err := syncResourcePath(resource)
			if err != nil {
				return err
			}

			// Open the local store so each poll resumes from the per-resource
			// version cursor instead of re-fetching all. The path is a local,
			// resolved on every invocation: see resolveDBPath.
			dbPath, err := resolveDBPath(dbFlag, "zotio")
			if err != nil {
				return err
			}

			if dbFlag == "" {
				if err := refuseLegacyGroupTail(cmd.Context(), resource, c.BaseURL, dbPath, workflowPath); err != nil {
					return err
				}
			}

			// Tail streams live and owns delivery per cycle; drop the spool so
			// root.go's post-run flush never fires (it would spool the whole
			// stream forever).
			sink := flags.deliverSink
			flags.deliverSpool.cleanup()
			flags.deliverSpool = nil

			// Polls, delivery, workflow and the idle wait all stop on this one
			// context, so a stop has one outcome wherever it lands.
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			previous := cmd.Context()
			cmd.SetContext(ctx)
			defer cmd.SetContext(previous)

			fmt.Fprintln(watchStatus(cmd, flags), tailStartBanner(resource, interval, follow))

			// Run a trigger after delivery. Delivered events are recorded as
			// owed before the cursor advances and cleared only after a
			// successful run, so a failing workflow is retried alone on later
			// polls instead of re-delivering its window. The owed record names
			// its workflow run, and an applied run keeps a completed checkpoint
			// until the record is cleared, so a crash after a successful run
			// clears the record at the next poll instead of replaying the
			// workflow; a run cut off mid-step still resumes from its
			// checkpoint, so steps with an ambiguous outcome should stay
			// idempotent. Without --workflow there is no hook, so no batch is
			// collected.
			var hook *tailTriggerHook
			if workflowPath != "" {
				var err error
				hook, err = newTailTriggerHook(dbPath, workflowPath, func(batch tailChangeBatch) error {
					// Never start a run after a stop: it would only leave a
					// checkpoint behind. The events stay owed.
					if err := cmd.Context().Err(); err != nil {
						return err
					}
					inv := workflowRunInvocation{
						Yes:              flags.yes,
						AllowDestructive: flags.allowDestructive,
						Agent:            flags.agent,
						NoInput:          flags.noInput,
						Group:            flags.group,
						GroupFromBase:    flags.groupFromBase,
						Config:           flags.configPath,
						MaxChanges:       workflowRunMaxChanges(flags),
						RunID:            batch.RunID,
					}
					// A spec that cannot be read is reported by the run
					// itself. Only a spec that reads trigger values gets the
					// batch, so any other spec runs exactly as before.
					if spec, err := readWorkflowRunSpec(workflowPath); err == nil && workflowRunSpecReadsTrigger(spec) {
						trigger, skip := tailWorkflowTrigger(resource, batch)
						if skip != "" {
							fmt.Fprintf(cmd.ErrOrStderr(), "[tail] %s workflow skipped: %s\n", time.Now().UTC().Format(time.RFC3339), skip)
							return nil
						}
						inv.Trigger = trigger
					}
					return runTriggeredWorkflowE(cmd.Context(), cmd, "tail", workflowPath, inv)
				})
				if err != nil {
					return err
				}
				hook.configPath = flags.configPath
			}

			poll := func() error {
				return withInstallationWriterLock(cmd, flags, "tail poll", func() error {
					// Opening may initialize or migrate the store. It belongs
					// to the same transaction as cursor load and publication.
					db, err := store.OpenWithContext(cmd.Context(), dbPath)
					if err != nil {
						return fmt.Errorf("opening local database: %w", err)
					}
					defer db.Close()
					emit := func() error {
						_, err := emitChangesWithHook(cmd.Context(), c, db, resource, path, sink, cmd.OutOrStdout(), hook)
						return err
					}
					if sink.Scheme == "file" {
						lockPath, _, err := outputWriterLockPath(sink.Target)
						if err != nil {
							return err
						}
						return withPathWriterLock(cmd, lockPath, "tail delivery", emit)
					}
					return emit()
				})
			}
			pollErr := poll()
			// A follow tail told to stop mid-poll did not fail; a single
			// poll that was stopped did not do its work.
			if pollErr != nil && (!follow || !stoppedByCancel(ctx, pollErr)) {
				if !follow || errors.Is(pollErr, errTailVersionUnavailable) {
					err := fmt.Errorf("initial tail poll: %w", pollErr)
					if errors.As(pollErr, new(tailReadError)) {
						return classifyAPIError(err, flags)
					}
					return err
				}
				fmt.Fprintln(cmd.ErrOrStderr(), tailPollErrorLine(pollErr))
			}

			// Honor --follow=false as a single poll.
			if !follow {
				return nil
			}

			// Wait a full interval after each poll, including failed polls.
			// This backs off retries even when a request outlasts the interval.
			timer := time.NewTimer(interval)
			defer timer.Stop()

			for {
				select {
				case <-ctx.Done():
					if !errors.Is(ctx.Err(), context.Canceled) {
						return ctx.Err()
					}
					fmt.Fprintln(watchStatus(cmd, flags), "\nShutting down gracefully...")
					return nil
				case <-timer.C:
					if err := poll(); err != nil && !stoppedByCancel(ctx, err) {
						if errors.Is(err, errTailVersionUnavailable) {
							return err
						}
						fmt.Fprintln(cmd.ErrOrStderr(), tailPollErrorLine(err))
					}
					timer.Reset(interval)
				}
			}
		},
	}

	cmd.Flags().StringVar(&resource, "resource", "", "Resource type to tail")
	cmd.Flags().DurationVar(&interval, "interval", 10*time.Second, "Poll interval")
	cmd.Flags().BoolVar(&follow, "follow", true, "Keep running (set --follow=false for single poll)")
	// Cursor persistence location.
	cmd.Flags().StringVar(&dbFlag, "db", "", "Path of zotio's own mirror, not of Zotero's database (default: ~/.local/share/zotio/data.db)")
	cmd.Flags().StringVar(&workflowPath, "workflow", "", "Run this workflow after a poll that emits events or still owes a failed run; previews unless --yes, and failed applied runs require zotio workflow run <spec> --yes --resume")
	cmd.Flags().BoolVar(&flags.allowDestructive, "allow-destructive", false, "Allow destructive steps in --workflow (requires --workflow)")

	return cmd
}

// tailPollErrorLine is the stderr line for a failed poll. A held trigger
// already delivered its events and moved the cursor, so its error says what
// was and was not delivered instead of claiming the cursor is held.
func tailPollErrorLine(err error) string {
	var held *tailTriggerHeldError
	if errors.As(err, &held) {
		return "[tail] " + sanitizeErrorForTerminal(err.Error())
	}
	return fmt.Sprintf("[tail] poll error: %s; holding the cursor for retry", sanitizeErrorForTerminal(err.Error()))
}

// tailStartBanner announces what this invocation will actually do.
//
// One-shot mode gets its own sentence. It returns after the initial poll, so
// it never builds a ticker and never reads --interval (see newTailCmd), and
// the follow banner therefore named an interval the run does not use and
// offered a Ctrl+C for a command that has already exited. That wording
// described a different command, and it is reachable in this release now
// that --follow=false --interval 0 is accepted instead of rejected.
func tailStartBanner(resource string, interval time.Duration, follow bool) string {
	if !follow {
		return fmt.Sprintf("Polling %s once (--follow=false); no interval is used", resource)
	}
	return fmt.Sprintf("Tailing %s every %s (Ctrl+C to stop)", resource, interval)
}

// tailKnownResources returns the change-feed resources tail can stream: the
// four resources with a /deleted bucket. Schema has no change feed and is
// omitted.
func tailKnownResources() []string {
	return []string{
		"collections",
		"items",
		"searches",
		"tags",
	}
}

// tailChangeBatch is one poll cycle's emitted events, in emission order, as
// the post-delivery hook sees them. It is also the on-disk form of the events
// a trigger still owes (see tailTriggerHook).
type tailChangeBatch struct {
	// Baseline marks the first poll (no stored cursor): its upserts list the
	// current records, not changes.
	Baseline bool                      `json:"baseline,omitempty"`
	Events   []workflowRunTriggerEvent `json:"events"`
	// RunID names the workflow run owed events are handed to. It is recorded
	// before the run starts, so a crash after the run completed but before the
	// owed record was cleared can find the completed run and clear the record
	// instead of replaying the workflow. Only the on-disk record carries it.
	RunID string `json:"run_id,omitempty"`
}

// merge returns the events a trigger owes once next is delivered on top of
// b.
//
// A baseline lists the current records, not changes, so it is never merged
// with a change batch: the change batch is kept and the listing dropped. A
// workflow that reads trigger values would skip a merged batch as "the first
// poll" and so lose the real changes in it; any other workflow still runs once
// on the kept batch. Of two baselines, the newer listing is kept.
//
// Between two change batches the latest event per resource and key wins: an
// event in next replaces an owed event for the same record, so a tag that was
// deleted and then created again is owed as an upsert, and a redelivered
// window (a held cursor) does not list an owed event twice. Order is otherwise
// preserved.
func (b tailChangeBatch) merge(next tailChangeBatch) tailChangeBatch {
	switch {
	case len(next.Events) == 0:
		return b
	case len(b.Events) == 0:
		next.RunID = b.RunID
		return next
	case next.Baseline && !b.Baseline:
		return b
	case b.Baseline:
		next.RunID = b.RunID
		return next
	}
	replaced := make(map[[2]string]struct{}, len(next.Events))
	for _, event := range next.Events {
		replaced[[2]string{event.Resource, event.Key}] = struct{}{}
	}
	merged := tailChangeBatch{RunID: b.RunID, Events: make([]workflowRunTriggerEvent, 0, len(b.Events)+len(next.Events))}
	for _, event := range b.Events {
		if _, ok := replaced[[2]string{event.Resource, event.Key}]; !ok {
			merged.Events = append(merged.Events, event)
		}
	}
	merged.Events = append(merged.Events, next.Events...)
	return merged
}

// tailTriggerHook is the --workflow trigger tail runs after delivery.
//
// The trigger is decoupled from delivery: once a poll's events reach every
// sink, they are recorded as owed (pendingPath), the cursor advances, and run
// is called with every owed event. Only a successful run clears the record.
// A workflow that fails every time is therefore retried alone on each poll,
// with any newer events added, and the delivered events are never sent to
// stdout or a sink again. Holding the cursor instead re-delivered the whole,
// growing window every interval.
type tailTriggerHook struct {
	// dbPath is the local database with symlinks resolved, so every spelling
	// of one database finds the same record; specPath is absolute.
	dbPath, specPath string
	// configPath is tail's own --config, which the workflow inherits.
	configPath string
	run        func(batch tailChangeBatch) error
}

func newTailTriggerHook(dbPath, specPath string, run func(batch tailChangeBatch) error) (*tailTriggerHook, error) {
	// Resolve every symlink component, including a final link whose target
	// the first poll has not created yet, so each spelling of one database
	// finds the same owed-trigger record before and after it exists.
	db, err := canonicalOutputPath(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolving the local database path: %w", err)
	}
	spec, err := filepath.Abs(specPath)
	if err != nil {
		return nil, fmt.Errorf("resolving workflow spec path: %w", err)
	}
	return &tailTriggerHook{dbPath: db, specPath: spec, run: run}, nil
}

// pendingPath keys the owed-trigger record by local database, resource,
// workflow spec, and API source. Two workflows tailing one resource each keep
// their own record, and so does each API source: the cursor is per source
// (store.GetLibraryVersion), so events owed on one source must never reach a
// run against another. The resource is one of tailKnownResources.
func (h *tailTriggerHook) pendingPath(resource, source string) string {
	sum := sha256.Sum256([]byte(h.specPath + "\x00" + source))
	return h.dbPath + ".tail-trigger-" + resource + "-" + hex.EncodeToString(sum[:8]) + ".json"
}

// loadTailPendingTrigger reads the owed events. A missing record owes
// nothing. An unreadable one fails the poll before anything is delivered:
// guessing would drop events the workflow never ran for.
func loadTailPendingTrigger(path, resource string) (tailChangeBatch, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return tailChangeBatch{}, nil
	}
	if err != nil {
		return tailChangeBatch{}, fmt.Errorf("reading the pending workflow trigger %s: %w", path, err)
	}
	var batch tailChangeBatch
	err = json.Unmarshal(data, &batch)
	if err == nil && len(batch.Events) == 0 {
		err = errors.New("missing delivered events")
	}
	if err == nil {
		for i, event := range batch.Events {
			validKind := event.Event == "upsert" || event.Event == "delete" || (resource == "items" && event.Event == "trash")
			if !validKind || event.Resource != resource || !validTailKey(resource, event.Key) {
				err = fmt.Errorf("invalid delivered event at index %d", i)
				break
			}
		}
	}
	if err != nil {
		return tailChangeBatch{}, fmt.Errorf("parsing the pending workflow trigger %s: %w; it lists delivered events the workflow has not run for, so repair it, or delete it to drop them", path, err)
	}
	return batch, nil
}

// A tag key is its literal name, including any whitespace.
func validTailKey(resource, key string) bool {
	return key != "" && (resource == "tags" || strings.TrimSpace(key) != "")
}

// settleCompleted finishes an acknowledgement a crash cut short. The owed
// record names the run it was handed to; if that run's completed checkpoint is
// still on disk, the workflow already ran for every owed event, so the record is
// cleared instead of running the workflow a second time. It must run before
// new events merge into the record: they were never part of that run.
func (h *tailTriggerHook) settleCompleted(pendingPath string, owed tailChangeBatch) (tailChangeBatch, error) {
	if owed.RunID == "" {
		return owed, nil
	}
	done, err := workflowRunCompleted(h.specPath, owed.RunID, h.configPath)
	if err != nil {
		return owed, err
	}
	if !done {
		return owed, refuseIncompleteWorkflowRun(h.specPath, owed.RunID)
	}
	if err := h.acknowledge(pendingPath, owed.RunID); err != nil {
		return owed, fmt.Errorf("clearing the workflow trigger of completed run %s: %w", owed.RunID, err)
	}
	return tailChangeBatch{}, nil
}

// acknowledge retires run runID in the order acknowledgeWorkflowRun documents.
// A failure to remove the completion record is only reported: the run is
// acknowledged and the leftover record is harmless.
func (h *tailTriggerHook) acknowledge(pendingPath, runID string) error {
	releaseErr, err := acknowledgeWorkflowRun(h.specPath, runID, h.configPath, func() error {
		return saveTailPendingTrigger(pendingPath, tailChangeBatch{})
	})
	if releaseErr != nil {
		fmt.Fprintf(os.Stderr, "warning: tail: %v\n", releaseErr)
	}
	return err
}

// ackSyncDir is a seam so tests can fail the directory sync that makes the
// removal of an owed marker durable.
var ackSyncDir = cliutil.SyncDir

// tornSidecarSyncDir is the directory barrier that makes a torn-line sidecar
// durable before the fragment is truncated away; a variable so tests can
// observe it.
var tornSidecarSyncDir = cliutil.SyncDir

// saveTailPendingTrigger durably publishes the owed events, or removes the
// record when nothing is owed. Callers hold the installation writer lock.
func saveTailPendingTrigger(path string, batch tailChangeBatch) error {
	if len(batch.Events) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing %s: %w", path, err)
		}
		// The removal is the acknowledgement of a completed run, so it must be
		// on stable storage before the caller releases the run's completion
		// record; otherwise power loss revives the record with no run to
		// recognize.
		if err := ackSyncDir(filepath.Dir(path)); err != nil {
			return fmt.Errorf("syncing the directory of %s: %w", path, err)
		}
		return nil
	}
	data, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	if err := cliutil.AtomicWriteDurableFile(path, append(data, '\n'), 0o600, 0o700); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// tailTriggerHeldError reports a failed trigger after delivery succeeded. The
// poll's events reached every sink and stay owed to the workflow; only the
// workflow is retried.
type tailTriggerHeldError struct {
	resource string
	// delivered counts this poll's new events; owed counts every delivered
	// event the workflow has not run for, including those.
	delivered, owed int
	// cursorHeld is set when unread deletions kept the cursor in place, so
	// this window's upserts are delivered again regardless of the trigger.
	cursorHeld bool
	err        error
}

func (e *tailTriggerHeldError) Error() string {
	if e.cursorHeld {
		return fmt.Sprintf("tail %s: triggered workflow failed: %v; delivered %d new event(s) this poll, but the cursor is held because deletions could not be read, so the next poll delivers this window's upserts again; the workflow still owes %d delivered event(s) and is retried on the next poll", e.resource, e.err, e.delivered, e.owed)
	}
	return fmt.Sprintf("tail %s: triggered workflow failed: %v; delivered %d new event(s) this poll and the cursor advanced; the %d delivered event(s) the workflow still owes are not re-delivered, and the next poll retries only the workflow", e.resource, e.err, e.delivered, e.owed)
}

func (e *tailTriggerHeldError) Unwrap() error { return e.err }

// tailWorkflowTrigger turns a batch into the trigger for a workflow that
// reads trigger values. A non-empty reason means the run is skipped: a
// baseline lists the whole current set rather than changes, and a batch
// above the bound is never cut down to a partial key list. A skip counts as
// a successful run and clears the owed events; they were still delivered.
func tailWorkflowTrigger(resource string, batch tailChangeBatch) (*workflowRunTrigger, string) {
	if batch.Baseline {
		return nil, fmt.Sprintf("the first %s poll lists %d current record(s), not changes; workflows that read trigger values start with the next poll", resource, len(batch.Events))
	}
	trigger, err := newWorkflowRunTrigger("tail", resource, batch.Events)
	if err != nil {
		return nil, err.Error() + "; run the workflow over an explicit scope instead"
	}
	return trigger, ""
}

// tailPageSize is the page size tail requests for a change window. Zotero's
// Web API answers 25 objects when no limit is sent and caps a request at 100,
// so every poll pages explicitly instead of trusting one response to hold the
// whole window.
const tailPageSize = 100

// tailMaxWindowAttempts bounds how often a change window is re-read from its
// start because the library moved while it was being paged.
const tailMaxWindowAttempts = 3

// tailReadError marks a failed read of the change feed, as opposed to a failed
// delivery or workflow, so its exit code names the API failure.
type tailReadError struct{ error }

func (e tailReadError) Unwrap() error { return e.error }

// errTailWindowMoved marks a window whose pages were read at different
// library versions.
var errTailWindowMoved = errors.New("the library changed while the change window was being read")

var errTailVersionUnavailable = errors.New("this Zotero endpoint does not support a verified change feed")

// fetchTailWindow reads every page of the change window since the given
// library version (0 = the whole current set) and returns its objects with the
// library version the window was read at.
//
// The returned version becomes the poll's cursor, so it may only describe a
// window that was read completely and at one version. Last-Modified-Version is
// the version of the whole library, not of the last object on a page: saving
// the first page's version after one response silently skipped every object
// past that page (Web API default: 25) for good. A page that reports a
// different version than the first means the library changed mid-walk, so
// offsets may have shifted and an object may sit on no page at all; the walk
// restarts, and after tailMaxWindowAttempts the poll fails with its cursor
// untouched. Any page failure likewise discards what was read.
func fetchTailWindow(ctx context.Context, c *client.Client, resource, path string, since int) ([]json.RawMessage, int, error) {
	for attempt := 1; ; attempt++ {
		items, version, err := fetchTailWindowOnce(ctx, c, resource, path, since)
		if err == nil {
			return items, version, nil
		}
		if !errors.Is(err, errTailWindowMoved) && !errors.Is(err, errTotalResultsChanged) {
			return nil, 0, err
		}
		if attempt >= tailMaxWindowAttempts {
			return nil, 0, fmt.Errorf("tail %s: %w on each of %d attempts; holding the cursor so the next poll retries: %w", resource, errTailWindowMoved, attempt, err)
		}
	}
}

// fetchTailWindowOnce walks the window once. Termination is judged by the
// server's Total-Results when usable. Zero-total tag windows confirm the end.
// Other endpoints that omit the count keep the short-page rule.
func fetchTailWindowOnce(ctx context.Context, c *client.Client, resource, path string, since int) ([]json.RawMessage, int, error) {
	var items []json.RawMessage
	var windowVersion int
	var totals pageTotals
	tags := isTagListing(path)
	var tagWalk *zeroTotalTagWalk
	var previous json.RawMessage
	for page := 0; ; page++ {
		start := len(items)
		params := map[string]string{
			"limit": strconv.Itoa(tailPageSize),
			"start": strconv.Itoa(start),
		}
		if since > 0 {
			params["since"] = strconv.Itoa(since)
			// /items leaves trashed items out, so a move to the trash would
			// pass the cursor unseen. The baseline lists live items only.
			if resource == "items" {
				params["includeTrashed"] = "1"
			}
		}
		body, version, totalHeader, err := c.GetWithVersionAndHeaderContext(ctx, path, params, "Total-Results")
		if err != nil {
			return nil, 0, tailReadError{err}
		}
		if version <= 0 && tagWalk == nil {
			return nil, 0, fmt.Errorf("tail %s: %w: no positive Last-Modified-Version at offset %d. %s", resource, errTailVersionUnavailable, start, tailWebSetup)
		}
		if page == 0 {
			windowVersion = version
		} else if version != windowVersion && tagWalk == nil {
			return nil, 0, fmt.Errorf("%w: page at offset %d is at version %d, the window began at %d", errTailWindowMoved, start, version, windowVersion)
		}

		pageItems, extractErr := decodeListPage[json.RawMessage](body, "change page")
		if extractErr != nil {
			err := fmt.Errorf("tail %s: %w", resource, extractErr)
			if tagWalk != nil {
				err = degradedErr(err)
			}
			return nil, 0, err
		}
		if page == 0 && tags && zeroTagTotal(totalHeader) && (len(pageItems) > 0 || !isLocalZoteroAPI(c.Plane())) {
			tagWalk = &zeroTotalTagWalk{version: version, seen: make(map[string]json.RawMessage)}
		}
		if tagWalk != nil {
			done, err := tagWalk.observe(totalHeader, version, start, tailPageSize, pageItems)
			if err != nil {
				return nil, 0, degradedErr(fmt.Errorf("tail %s: %w", resource, err))
			}
			if done {
				return items, windowVersion, nil
			}
			items = append(items, pageItems...)
			continue
		}
		if tags {
			if err := validateTagRows(pageItems, start, nil); err != nil {
				return nil, 0, err
			}
		}
		if err := totals.observe(totalHeader, start, len(pageItems)); err != nil {
			if errors.Is(err, errTotalResultsChanged) {
				return nil, 0, err
			}
			return nil, 0, fmt.Errorf("tail %s: change page at offset %d: %w", resource, start, err)
		}
		// A server that ignores start answers the same page every time.
		// Distinct objects cannot repeat byte for byte, so a repeat is a
		// stuck walk, not more data.
		if len(pageItems) > 0 && bytes.Equal(body, previous) {
			return nil, 0, fmt.Errorf("tail %s: the API ignored start=%d and repeated the previous page", resource, start)
		}
		previous = body
		items = append(items, pageItems...)

		if totals.known {
			if err := totals.finish(len(items)); err == nil {
				return items, windowVersion, nil
			} else if len(pageItems) == 0 {
				return nil, 0, fmt.Errorf("tail %s: change window ended early: %w", resource, err)
			}
			continue
		}
		if len(pageItems) < tailPageSize {
			return items, windowVersion, nil
		}
	}
}

// emitChangesWithHook polls one resource for changes since the stored tail
// cursor, emits upsert/trash/delete NDJSON events for the cycle, routes them to the
// deliver sink, and advances the cursor. It returns the number of emitted
// events. Tail is a deduplicated version-cursor change feed rather than a
// full re-fetch each poll. The cursor is namespaced "tail:<resource>" in
// sync_state so it never collides with sync's own checkpoint.
//
// A non-nil hook runs a triggered workflow after delivery. The delivered
// events are recorded as owed before the cursor is saved, and the run gets
// every owed event; a failure leaves them owed for the next poll, which
// retries the workflow without re-delivering them (tailTriggerHook). A crash
// after a successful run, before the record is cleared, finds the run's
// completed checkpoint at the next poll (settleCompleted) and clears the record
// without running the workflow again.
func emitChangesWithHook(ctx context.Context, c *client.Client, db *store.Store, resource, path string, sink DeliverSink, w io.Writer, hook *tailTriggerHook) (int, error) {
	cursorKey := "tail:" + resource
	cursor, err := db.GetLibraryVersion(cursorKey, c.BaseURL)
	if err != nil {
		return 0, fmt.Errorf("tail %s: reading cursor: %w", resource, err)
	}
	var owed tailChangeBatch
	var pendingPath string
	if hook != nil {
		pendingPath = hook.pendingPath(resource, c.BaseURL)
		if owed, err = loadTailPendingTrigger(pendingPath, resource); err != nil {
			return 0, fmt.Errorf("tail %s: %w", resource, err)
		}
		if owed, err = hook.settleCompleted(pendingPath, owed); err != nil {
			return 0, fmt.Errorf("tail %s: %w", resource, err)
		}
	}

	// params carries only the since filter: /deleted is a single bucketed
	// document, not a paginated list, so it takes no limit or start.
	params := map[string]string{}
	if cursor > 0 {
		params["since"] = strconv.Itoa(cursor)
	}

	// The whole change window is read before anything is emitted or the
	// cursor moves: the version saved below is the library version of the
	// WHOLE window, so it is only valid once every page of it was seen.
	//
	// An old desktop leaves local changes out of a filtered window, so there
	// every poll reads the whole listing and compares it with the last one.
	since := cursor
	readAll := desktopSinceMissesLocalChanges(ctx, c, resource)
	var seenPath string
	var lastSeen, nowSeen tailLocalSeen
	if readAll {
		if seenPath, err = tailLocalSeenPath(ctx, db, resource, c.BaseURL); err != nil {
			return 0, fmt.Errorf("tail %s: %w", resource, err)
		}
		if cursor > 0 {
			if lastSeen, err = loadTailLocalSeen(seenPath); err != nil {
				return 0, fmt.Errorf("tail %s: %w", resource, err)
			}
		}
		since, nowSeen = 0, tailLocalSeen{}
	}
	items, newVer, err := fetchTailWindow(ctx, c, resource, path, since)
	if err != nil {
		return 0, err
	}
	if newVer < cursor {
		// One stale answer must not replay the library: ask again first.
		if items, newVer, err = fetchTailWindow(ctx, c, resource, path, since); err != nil {
			return 0, err
		}
	}
	if newVer < cursor {
		// The versions started over: Zotero 10 counts its own, and a restored
		// library can go back. No window since the old cursor would ever hold
		// a change again, so start with the current records.
		fmt.Fprintf(os.Stderr, "warning: tail %s: the library version went back from %d to %d; starting again from the current records\n", resource, cursor, newVer)
		cursor = 0
		delete(params, "since")
		if items, newVer, err = fetchTailWindow(ctx, c, resource, path, 0); err != nil {
			return 0, err
		}
		if err := db.ResetLibraryVersionContext(ctx, cursorKey, c.BaseURL, 0); err != nil {
			return 0, fmt.Errorf("tail %s: resetting cursor: %w", resource, err)
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	now := time.Now().UTC().Format(time.RFC3339)
	emitted := 0
	batch := tailChangeBatch{Baseline: cursor <= 0}
	recordEvent := func(event, key string) {
		if hook != nil {
			batch.Events = append(batch.Events, workflowRunTriggerEvent{Event: event, Resource: resource, Key: key})
		}
	}

	// Matching the advertised row count is not sufficient if pages overlap.
	// Old desktops already track the same keys in nowSeen.
	var listed map[string]bool
	if !readAll && resource != "tags" {
		listed = make(map[string]bool, len(items))
	}
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			return 0, fmt.Errorf("tail %s: decoding change object %d: %w", resource, i, err)
		}
		if obj == nil {
			return 0, fmt.Errorf("tail %s: decoding change object %d: expected JSON object", resource, i)
		}
		// Identity uses the shared extractor so per-resource keys keep
		// working (tags identify by name, everything else by key). An object
		// without identity would otherwise emit a null-key event and advance
		// the cursor past a window that can never be recovered, so fail the
		// poll and hold the cursor instead.
		key := store.ExtractResourceID(resource, obj)
		if key == "" {
			return 0, fmt.Errorf("tail %s: decoding change object %d: missing resource identity", resource, i)
		}
		if resource == "tags" {
			// /deleted identifies tags by name, not the mirror's name/type ID.
			key = fmt.Sprintf("%v", store.LookupFieldValue(obj, "tag"))
		}
		if _, repeated := nowSeen[key]; repeated || listed[key] {
			return 0, fmt.Errorf("tail %s: duplicate change object at offset %d; holding the cursor", resource, i)
		}
		if listed != nil {
			listed[key] = true
		}
		if readAll {
			fingerprint := tailFingerprint(item)
			nowSeen[key] = fingerprint
			if cursor > 0 && !lastSeen.changed(key, fingerprint, obj, cursor) {
				continue
			}
		}
		eventType := "upsert"
		if resource == "items" && cursor > 0 && planeItemTrashed(item) {
			eventType = "trash"
		}
		event := map[string]any{
			"event":     eventType,
			"resource":  resource,
			"key":       key,
			"version":   store.LookupFieldValue(obj, "version"),
			"timestamp": now,
			"data":      obj,
		}
		if err := enc.Encode(event); err != nil {
			return emitted, err
		}
		emitted++
		recordEvent(eventType, key)
	}

	// Deletions only make sense once a baseline cursor exists: the first
	// poll (cursor == 0) emits the full current set as upserts and skips
	// /deleted, which is the intended change-feed bootstrap.
	//
	// A failure here is classified rather than uniformly warned past, because
	// the two cases have opposite correct responses:
	//
	//   - The plane does not implement /deleted at all. The Zotero local API
	//     404s it, and local is the default base, so this is the steady state
	//     for most users. No deletion can be missed by advancing, because none
	//     is observable on this plane ever. Holding the cursor here would wedge
	//     the feed permanently and re-emit the whole window every poll.
	//   - Anything else (5xx, timeout, connection reset). Deletions may well
	//     exist in this window and were simply not retrieved. Advancing the
	//     cursor past them loses them permanently, since the next poll asks
	//     for changes strictly after newVer. Hold the cursor so the window is
	//     retried; the upserts already emitted redeliver, which is the
	//     at-least-once contract a change feed is allowed to have.
	deletionsIncomplete := false
	if cursor > 0 {
		delBody, deletedVersion, derr := c.GetWithVersionContext(ctx, "/deleted", params)
		if derr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			var apiErr *client.APIError
			if errors.As(derr, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusNotImplemented) {
				tailDeletionsUnsupportedOnce.Do(func() {
					fmt.Fprintf(os.Stderr, "warning: tail %s: this Zotero API does not implement /deleted (HTTP %d); deletions will not be reported on this feed\n", resource, apiErr.StatusCode)
				})
			} else {
				deletionsIncomplete = true
				fmt.Fprintf(os.Stderr, "warning: tail %s: fetching deletions failed: %s; holding the cursor at %d so this window is retried (upserts may repeat)\n", resource, sanitizeErrorForTerminal(derr.Error()), cursor)
			}
		} else {
			var buckets map[string][]string
			if err := json.Unmarshal(delBody, &buckets); err != nil {
				return 0, fmt.Errorf("tail %s: decoding deletions: %w", resource, err)
			}
			if buckets[resource] == nil {
				// Reading it as empty would lose the deletions of this window.
				return 0, fmt.Errorf("tail %s: the deletion feed has no list of %s", resource, resource)
			}
			if deletedVersion < newVer {
				if deletedVersion <= cursor {
					return 0, fmt.Errorf("tail %s: /deleted version %d does not advance the cursor at %d", resource, deletedVersion, cursor)
				}
				// Later upserts can repeat, but we must not skip deletions
				// between the feed's snapshot and the listing's.
				newVer = deletedVersion
			}
			for _, k := range buckets[resource] {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				if !validTailKey(resource, k) {
					return 0, fmt.Errorf("tail %s: the deletion feed contains an empty key", resource)
				}
				// A restore can recreate an erased key. Keep the listing's
				// event. If the feed names a real deletion after the listing,
				// the next poll sees it because we save the lower version.
				// Tag names do not identify distinct tag types.
				if _, present := nowSeen[k]; present || listed[k] {
					continue
				}
				event := map[string]any{
					"event":     "delete",
					"resource":  resource,
					"key":       k,
					"timestamp": now,
				}
				if err := enc.Encode(event); err != nil {
					return emitted, err
				}
				emitted++
				recordEvent("delete", k)
			}
		}
	}

	// Delivery is all-or-nothing per batch from the cursor's perspective.
	// The cursor below advances only after the stdout write, every
	// configured sink acknowledgment (a 2xx webhook response, a completed
	// file write+sync+close), the owed-trigger record (when --workflow is
	// set), and the cursor save itself all succeed. Any failure returns
	// before the save, so the next poll re-fetches the same window via since
	// and redelivers the whole batch: duplicates are possible (at-least-once;
	// webhook receivers must be idempotent). A failed file append rolls back
	// to its original size, and the next append first moves aside any final
	// line a crash or failed rollback left without its newline, so a retried
	// batch always starts on a fresh line. There is deliberately no
	// per-event checkpoint: for delivery, the held cursor IS the retry state.
	// The triggered workflow is not part of delivery. It runs after the
	// cursor save, and its retry state is the owed-trigger record, so a
	// failing workflow never redelivers events. This per-cycle delivery
	// bypasses the shared deliver_spool path on purpose (newTailCmd drops
	// the spool so the post-run flush never fires), so a batch reaches its
	// sink here and never again through root.go; postDeliverWebhook makes a
	// single POST attempt with no application retry, so no hidden retry can
	// deliver after the cursor has moved.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	out := buf.Bytes()
	if len(out) > 0 {
		if _, err := w.Write(out); err != nil {
			return emitted, err
		}
		switch sink.Scheme {
		case "webhook":
			if err := deliverWebhook(ctx, sink.Target, out, true); err != nil {
				return emitted, fmt.Errorf("tail %s: delivering webhook: %w", resource, err)
			}
		case "file":
			dir := filepath.Dir(sink.Target)
			if dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return emitted, fmt.Errorf("tail %s: creating delivery directory: %w", resource, err)
				}
			}
			if err := quarantineTornFinalLine("tail "+resource, sink.Target, nil); err != nil {
				return emitted, fmt.Errorf("tail %s: repairing delivery file: %w", resource, err)
			}
			f, err := openAppendEnd(sink.Target)
			if err != nil {
				return emitted, fmt.Errorf("tail %s: opening delivery file: %w", resource, err)
			}
			if err := appendTailBatch(f, out); err != nil {
				_ = f.Close()
				return emitted, fmt.Errorf("tail %s: writing delivery file: %w", resource, err)
			}
			if err := f.Close(); err != nil {
				return emitted, fmt.Errorf("tail %s: closing delivery file: %w", resource, err)
			}
		}
	}

	// Record the delivered events as owed before the cursor moves past
	// them: a crash after the save must still run the workflow for them.
	owed = owed.merge(batch)
	if hook != nil && len(owed.Events) > 0 && (len(batch.Events) > 0 || owed.RunID == "") {
		// The run ID is durable before the run starts so a crash after the
		// run completed can find it again (settleCompleted).
		if owed.RunID == "" {
			owed.RunID = mutation.NewRunID(time.Now())
		}
		if err := saveTailPendingTrigger(pendingPath, owed); err != nil {
			return emitted, fmt.Errorf("tail %s: recording the workflow trigger: %w", resource, err)
		}
	}

	// Saved before the cursor: a crash in between repeats nothing, because the
	// next poll compares with this listing whatever the cursor says.
	if readAll && !deletionsIncomplete && (lastSeen == nil || !maps.Equal(lastSeen, nowSeen)) {
		if err := saveTailLocalSeen(seenPath, nowSeen); err != nil {
			return emitted, fmt.Errorf("tail %s: recording the listing: %w", resource, err)
		}
	}

	if newVer > cursor && !deletionsIncomplete {
		if err := db.SaveLibraryVersion(cursorKey, c.BaseURL, newVer); err != nil {
			return emitted, fmt.Errorf("tail %s: saving cursor: %w", resource, err)
		}
	}

	if hook != nil && len(owed.Events) > 0 {
		if err := hook.run(owed); err != nil {
			return emitted, &tailTriggerHeldError{
				resource:   resource,
				delivered:  emitted,
				owed:       len(owed.Events),
				cursorHeld: deletionsIncomplete,
				err:        err,
			}
		}
		if err := hook.acknowledge(pendingPath, owed.RunID); err != nil {
			return emitted, fmt.Errorf("tail %s: clearing the workflow trigger after a successful run (the next poll finds the completed run and clears it without running it again): %w", resource, err)
		}
	}
	return emitted, nil
}

// openAppendEnd opens path for an appendTailBatch write positioned at its end.
// It does not use O_APPEND: on Windows an append-only handle lacks
// FILE_WRITE_DATA, so the rollback Truncate after a failed write or sync would
// fail. Callers hold the file's writer lock, so no other writer moves the end.
func openAppendEnd(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// tailAppendFile keeps the durable append operation testable with short writes
// and sync failures, without replacing process-wide filesystem functions.
type tailAppendFile interface {
	Stat() (os.FileInfo, error)
	Write([]byte) (int, error)
	Truncate(int64) error
	Sync() error
}

func appendTailBatch(f tailAppendFile, batch []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	n, err := f.Write(batch)
	if err == nil && n != len(batch) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		return nil
	}
	if truncateErr := f.Truncate(info.Size()); truncateErr != nil {
		return errors.Join(err, fmt.Errorf("rolling back delivery append: %w", truncateErr))
	}
	if syncErr := f.Sync(); syncErr != nil {
		return errors.Join(err, fmt.Errorf("syncing delivery rollback: %w", syncErr))
	}
	return err
}

// quarantineTornFinalLine repairs an append-only JSONL file (tail delivery,
// feedback ledger) before the next append. A killed append, or a failed append whose rollback also failed,
// leaves a final fragment with no newline; the batch that follows is a
// redelivery of the same window (the cursor never moved past it), and
// appended as is it would glue its first event to the fragment. The bytes
// after the last newline are moved to a sibling sidecar for diagnosis and the
// file is truncated back to its last complete line, as the mutation journal
// does for a torn record. A fragment is never terminated in place: its batch
// is redelivered in full, so keeping it would duplicate an event. Callers
// hold the delivery file's writer lock.
func quarantineTornFinalLine(label, path string, keep func([]byte) bool) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return fmt.Errorf("reading the final byte: %w", err)
	}
	if last[0] == '\n' {
		return nil
	}

	// Scan back from the end for the last newline; the file may hold a long
	// history, and only its final line matters.
	var chunk [4096]byte
	prefixLen := int64(0)
	for end := size; end > 0; {
		start := max(int64(0), end-int64(len(chunk)))
		part := chunk[:end-start]
		if _, err := f.ReadAt(part, start); err != nil {
			return fmt.Errorf("reading the final line: %w", err)
		}
		if i := bytes.LastIndexByte(part, '\n'); i >= 0 {
			prefixLen = start + int64(i) + 1
			break
		}
		end = start
	}
	torn := make([]byte, size-prefixLen)
	if _, err := f.ReadAt(torn, prefixLen); err != nil {
		return fmt.Errorf("reading the final line: %w", err)
	}
	if keep != nil && keep(torn) {
		if _, err := f.WriteAt([]byte{'\n'}, size); err != nil {
			return fmt.Errorf("terminating the final line: %w", err)
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("syncing the terminated final line: %w", err)
		}
		return nil
	}
	sidecar, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".torn-*")
	if err != nil {
		return fmt.Errorf("quarantining the incomplete final line: %w", err)
	}
	// The sidecar is the diagnostic copy of a repair that has not happened yet.
	// Until the file is truncated and synced the fragment is still in place and
	// the next poll repeats the whole repair, so a failed attempt must not leave
	// one more copy behind each time.
	repaired := false
	defer func() {
		if !repaired {
			_ = os.Remove(sidecar.Name())
		}
	}()
	if err := sidecar.Chmod(0o600); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("securing the incomplete final line: %w", err)
	}
	if _, err := sidecar.Write(torn); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("quarantining the incomplete final line: %w", err)
	}
	if err := sidecar.Sync(); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("syncing the incomplete final line: %w", err)
	}
	if err := sidecar.Close(); err != nil {
		return fmt.Errorf("closing the incomplete final line: %w", err)
	}
	// Make the sidecar entry durable before the fragment leaves the file, so a
	// crash cannot lose both copies.
	if err := tornSidecarSyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("syncing the incomplete final line's directory: %w", err)
	}
	if err := f.Truncate(prefixLen); err != nil {
		return fmt.Errorf("truncating the incomplete final line: %w", err)
	}
	// From here the fragment is gone from the file, so the sidecar is its only
	// copy and stays even if the sync below fails.
	repaired = true
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing the repaired file: %w", err)
	}
	fmt.Fprintf(os.Stderr, "warning: %s: %s ended in an incomplete line from an earlier failed append; moved its %d byte(s) to %s so the next append starts on a new line\n", label, path, len(torn), sidecar.Name())
	return nil
}
