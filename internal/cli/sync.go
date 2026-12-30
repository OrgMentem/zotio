// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// syncResult holds the outcome of syncing a single resource.
type syncResult struct {
	Resource string
	Count    int
	Err      error
	Warn     error
	// Incomplete is set when the pass stopped before the end of the resource
	// (page cap or repeated cursor) and left a resume cursor. The rows it
	// fetched are stored; the resource is not fully mirrored.
	Incomplete string
	Duration   time.Duration
	// Deferred is the completion stamp of a deletion-feed pass on the Web
	// API plane, left for the run's deletion step to commit (sync_deleted.go).
	Deferred *syncDeferredCheckpoint
}

type syncEventWriterContextKey struct{}

func emitSyncEvent(ctx context.Context, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	writer, _ := ctx.Value(syncEventWriterContextKey{}).(io.Writer)
	if writer == nil {
		writer = io.Discard
	}
	_, _ = writer.Write(append(b, '\n'))
}

// syncEventWriter serializes the JSONL sync events emitted by the concurrent
// worker pool onto a single underlying writer (cmd stdout), which is not itself
// safe for concurrent Write.
type syncEventWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncEventWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// emitSyncResourceError emits the sync_error event of one failed resource.
// Every syncResult carrying an error passes here exactly once: from
// syncResourcePass, or from the pool for a resource it never ran.
func emitSyncResourceError(ctx context.Context, resource string, err error) {
	if humanFriendly {
		return
	}
	emitSyncEvent(ctx, struct {
		Event    string `json:"event"`
		Resource string `json:"resource"`
		Error    string `json:"error"`
	}{
		Event:    "sync_error",
		Resource: resource,
		Error:    err.Error(),
	})
}

// quietSyncEvents is the --quiet event sink: progress and success events are
// dropped, failures and warnings go to w (stderr).
type quietSyncEvents struct{ w io.Writer }

func (q quietSyncEvents) Write(p []byte) (int, error) {
	var event struct {
		Event string `json:"event"`
	}
	if json.Unmarshal(p, &event) == nil {
		switch event.Event {
		case "sync_error", "sync_warning", "sync_anomaly":
			return q.w.Write(p)
		}
	}
	return len(p), nil
}

// errSyncNotRun marks a resource the pool never executed. Cancellation is the
// only way that happens today, but a nil error here would read as success, so
// the result carries this instead of ctx.Err() when the context is somehow
// still live.
var errSyncNotRun = errors.New("resource not synced: the worker pool stopped first")

func processDequeuedSyncResource(ctx context.Context, resource string, results chan<- syncResult, syncOne func(string) syncResult) bool {
	if ctx.Err() != nil {
		// Report the dequeued-but-unrun resource rather than dropping it: a
		// resource missing from the result set is indistinguishable from one
		// the caller never asked for.
		emitSyncResourceError(ctx, resource, ctx.Err())
		results <- syncResult{Resource: resource, Err: ctx.Err()}
		return false
	}
	results <- syncOne(resource)
	return true
}

// reportUnrunSyncResources completes the result set after the workers stop on
// cancellation: a resource still in the work channel must yield a result, or a
// cancelled sync silently reports fewer resources than it was given.
func reportUnrunSyncResources(ctx context.Context, work <-chan string, results chan<- syncResult) {
	err := ctx.Err()
	if err == nil {
		err = errSyncNotRun
	}
	for resource := range work {
		emitSyncResourceError(ctx, resource, err)
		results <- syncResult{Resource: resource, Err: err}
	}
}

// startSyncPool runs syncOne for each resource on concurrency workers and, once
// they are all done, for the resource named last ("" for none). The returned
// channel yields exactly one result per resource, cancelled or not, then closes.
func startSyncPool(ctx context.Context, resources []string, last string, concurrency int, syncOne func(string) syncResult) <-chan syncResult {
	work := make(chan string, len(resources))
	for _, resource := range resources {
		work <- resource
	}
	close(work)
	results := make(chan syncResult, len(resources)+1)
	var wg sync.WaitGroup
	for range min(concurrency, len(resources)) {
		wg.Go(func() { runSyncWorker(ctx, work, results, syncOne) })
	}
	go func() {
		defer close(results)
		wg.Wait()
		reportUnrunSyncResources(ctx, work, results)
		if last != "" {
			processDequeuedSyncResource(ctx, last, results, syncOne)
		}
	}()
	return results
}

func runSyncWorker(ctx context.Context, work <-chan string, results chan<- syncResult, syncOne func(string) syncResult) {
	for {
		select {
		case <-ctx.Done():
			return
		case resource, ok := <-work:
			if !ok {
				return
			}
			// Stop workers between resources when the sync context is canceled.
			if !processDequeuedSyncResource(ctx, resource, results, syncOne) {
				return
			}
		}
	}
}

// syncChangeSummary is the typed change signal of one sync run. watch
// --workflow-on-change reads it in-process instead of parsing sync output or
// timestamps; sync's own output and exit codes never show it.
//
// Upserted counts mirror rows a page write created, rewrote with different
// content, or removed. A row the plane re-sends unchanged is not a change:
// tags and schema rows carry no version, so a plane without a usable cursor
// refetches them whole on every pass. Deleted counts rows reaped because
// their objects no longer exist upstream (incremental reconciliation or a
// full pass's sweep).
//
// Complete is true only when sync returned success, no selected resource
// failed, and incremental reconciliation completed without repair failures.
// A resource skipped for lack of access stays a warning, as in plain sync.
type syncChangeSummary struct {
	Upserted int
	Deleted  int
	Complete bool
}

type syncChangeTrackerContextKey struct{}

// syncChangeTracker accumulates one run's change counts across the
// concurrent sync workers. trackSyncRun installs one for every sync run.
type syncChangeTracker struct {
	upserted  atomic.Int64
	deleted   atomic.Int64
	resources sync.Map // store resource type -> *atomic.Int64, its changed and reaped rows
}

func syncChangeTrackerFrom(ctx context.Context) *syncChangeTracker {
	tracker, _ := ctx.Value(syncChangeTrackerContextKey{}).(*syncChangeTracker)
	return tracker
}

func (t *syncChangeTracker) addDeleted(resource string, n int) {
	if t != nil && n > 0 {
		t.deleted.Add(int64(n))
		t.add(resource, n)
	}
}

func (t *syncChangeTracker) add(resource string, rows int) {
	count, _ := t.resources.LoadOrStore(resource, new(atomic.Int64))
	count.(*atomic.Int64).Add(int64(rows))
}

// changedRows is the number of rows of resource changed or reaped so far; 0
// without a tracker.
func (t *syncChangeTracker) changedRows(resource string) int {
	if t == nil {
		return 0
	}
	count, ok := t.resources.Load(resource)
	if !ok {
		return 0
	}
	return int(count.(*atomic.Int64).Load())
}

func (t *syncChangeTracker) changedResources() []string {
	var changed []string
	t.resources.Range(func(resource, _ any) bool {
		changed = append(changed, resource.(string))
		return true
	})
	return changed
}

// syncRowRef names one mirror row by its store resource type and id.
type syncRowRef struct {
	resource string
	id       string
}

// syncRowImage is one row's stored payload. known is false when the read
// failed; such a row counts as changed rather than hiding a change.
type syncRowImage struct {
	known   bool
	present bool
	data    string
}

func readSyncRowImages(ctx context.Context, db *store.Store, refs []syncRowRef) []syncRowImage {
	images := make([]syncRowImage, len(refs))
	for i, ref := range refs {
		data, err := db.GetContext(ctx, ref.resource, ref.id)
		switch {
		case err == nil:
			images[i] = syncRowImage{known: true, present: true, data: string(data)}
		case errors.Is(err, store.ErrNotFound):
			images[i] = syncRowImage{known: true}
		}
	}
	return images
}

// trackSyncRowChanges runs write and, when the run tracks changes, counts
// the rows it actually changed by comparing each named row before and after.
// A version-guarded no-op and an identical refetch therefore count nothing.
// rowRefs runs only when tracking, so an untracked sync decodes nothing extra.
//
// The two reads and the write are one serialized unit (store.WithWriteLease):
// sync runs several resource workers concurrently (default 4) and they share
// rows — items and items-trash always pair, and each page write reconciles the
// opposite item state — so a diff taken around an unlocked write counted
// another worker's write as this one's, and `watch --workflow-on-change` ran
// the workflow after a cycle that changed nothing. An untracked sync takes no
// lease and keeps the plain per-write locking.
func trackSyncRowChanges(ctx context.Context, db *store.Store, rowRefs func() []syncRowRef, write func(context.Context) error) error {
	tracker := syncChangeTrackerFrom(ctx)
	if tracker == nil {
		return write(ctx)
	}
	refs := rowRefs()
	return db.WithWriteLease(ctx, func(ctx context.Context) error {
		before := readSyncRowImages(ctx, db, refs)
		if err := write(ctx); err != nil {
			return err
		}
		after := readSyncRowImages(ctx, db, refs)
		var changed int64
		for i := range refs {
			if syncRowChanged(before[i], after[i]) {
				changed++
				tracker.add(refs[i].resource, 1)
			}
		}
		tracker.upserted.Add(changed)
		return nil
	})
}

func newSyncCmd(flags *rootFlags) *cobra.Command {
	return newSyncCmdWithSummary(flags, nil)
}

// newSyncCmdWithSummary builds the sync command. A non-nil summary receives
// the run's change counts and completeness when RunE returns; see
// syncChangeSummary. A nil summary is the plain `zotio sync` command.
func newSyncCmdWithSummary(flags *rootFlags, summary *syncChangeSummary) *cobra.Command {
	var resources []string
	var full bool
	var sinceVersion int
	var concurrency int
	var dbFlag string
	var maxPages int
	var latestOnly bool
	var strict bool
	var fulltext bool

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Mirror the Zotero read API into local SQLite for offline search and analysis",
		// Sync populates the store; it must never be gated by a synced-store preflight.
		Annotations: map[string]string{"zotio:preflight": "skip"},
		Long: `Mirror data from the Zotero read API into a local SQLite database. One
direction only: it pulls into the mirror and never writes to Zotero.

The read API is normally the Zotero desktop local API (http://localhost:23119),
NOT api.zotero.org — so this mirrors what the desktop app currently holds, which
lags your cloud library until Zotero itself syncs. 'zotio doctor' names the plane
each cursor came from under cache.resources[].cursor_source. Version numbers are
per-plane, so changing the configured base URL discards the cursor and resyncs.

Supports resumable incremental sync (only fetches new data since the last sync)
and full resync (--full, which also discards stored per-row versions).
Once synced, use the 'search' command for instant full-text search.

Against api.zotero.org, an incremental sync also reads the deletion feed
(/deleted) once per run and removes the items, collections and saved searches
deleted since the last sync, after a keyed read confirms each one is still
gone (a restore can re-create an object under its old key). The checkpoints
advance only together with those removals. A local write zotio had not seen
confirmed for a deleted object is dropped and reported as deleted_upstream.
The feed covers only changes after the stored version: objects deleted before
this version of zotio first synced the mirror leave it on one
'zotio sync --full', which also drops local writes for items no longer in the
library. The desktop local API has no deletion feed; there, objects deleted
elsewhere leave the mirror on the next 'zotio sync --full' (deleted
collections, trash rows and tags on any sync).

One mirror holds one library. When the API serves another library than the one
the mirror holds (Zotero desktop open with another account or profile, one --db
file for two libraries, or a wrong base URL), sync exits 9 and changes nothing.
Use --db for a second mirror, or 'zotio sync --full --max-pages 0' to replace
this one.

--since-version needs a completed sync of each selected resource from the same
API; without one, sync exits 9 before any request and asks for a plain
'zotio sync' first. A --since-version above the stored version stores the rows
but keeps the stored version, so the next plain sync reads the changes between.
Zotero 7 to 9 leave changes they have not uploaded to zotero.org out of an
incremental listing. Against such a desktop, sync reads all items, trash,
collections and saved searches on every run, about one local request per 100
objects. --since-version and --latest-only keep the filter and can miss those
changes. Zotero 10 and later list them, so sync asks only for changes there.

--max-pages and --latest-only cap a pass: a capped first pass keeps its resume
point and does not count as a completed sync.

Per-item-type schema resources are excluded from the default sync because each
selected resource makes one request per cached item type. Select
schema-item-type-fields or schema-item-type-creator-types explicitly after the
schema resource has populated the item-type list. Each dependent run probes the
live /itemTypes endpoint and exits 9 with remediation when that cached
prerequisite is stale.

Exit codes & warnings:
  Resources the API denies access to (HTTP 403, or HTTP 400 with an
  access-policy body) are reported as warnings rather than failing the
  run, except items, items-top and items-trash: the run then exits 4.
  In --json mode each is emitted as a {"event":"sync_warning",...}
  line carrying status, reason, and message fields, and a final
  {"event":"sync_summary",...} aggregates the run.

  An unknown or blank name in --resources exits 2 before any request. In JSON
  output each failed resource has one {"event":"sync_error",...} line. --quiet
  prints no events on success; errors and warnings go to stderr.

  A dependent per-item-type schema resource exits 13 when any fan-out request
  fails after another request succeeds. An incremental sync whose deletion feed
  fails or reports no library version exits 13 and keeps its checkpoints, so
  the next run retries the same window. The sync_summary event reports
  reaped (removed rows per resource) and deleted_upstream.
  A full sync exits non-zero when any
  selected resource does not complete. The items, items-top and items-trash
  resources are critical: if any fails, the run exits 13 and reports 'Sync incomplete',
  regardless of --strict. Exit 0 otherwise when at least one resource synced. Pass
  --strict to exit non-zero on any other per-resource failure. Exit is always
  non-zero when every selected resource failed, regardless of --strict.`,
		Example: `  # Sync all resources
  zotio sync

  # Sync specific resources only
  zotio sync --resources collections,items

  # Cache per-item-type field validity (one request per cached item type)
  zotio sync --resources schema-item-type-fields

  # Full resync (ignore previous checkpoint)
  zotio sync --full

  # Incremental sync: only objects modified since a Zotero library version
  zotio sync --since-version 4521

  # Parallel sync with 8 workers
  zotio sync --concurrency 8

  # Latest-only: refresh head of each resource, no historical backfill
  zotio sync --latest-only`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if full && latestOnly && sinceVersion == 0 {
				return usageErr(errors.New("--full reads everything and --latest-only one page; pass one of them"))
			}
			if flags.dryRun {
				return usageErr(fmt.Errorf("sync cannot preview: --dry-run is not supported (it would still have to fetch and write the local mirror)"))
			}
			if sinceVersion < 0 {
				return usageErr(fmt.Errorf("invalid --since-version %d: must be 0 (use the stored checkpoint) or greater", sinceVersion))
			}
			if maxPages < 0 {
				return usageErr(fmt.Errorf("invalid --max-pages %d: must be 0 (unlimited) or greater", maxPages))
			}
			// A blank --resources value parses to no names, which must not
			// read as "sync the default set".
			requested := resources
			if cmd.Flags().Changed("resources") && len(requested) == 0 {
				requested = []string{""}
			}
			if err := validateSyncResources(requested); err != nil {
				return err
			}
			// --quiet silences the human progress lines too: every report
			// becomes an event, and quietSyncEvents keeps failures and warnings.
			if flags.quiet {
				defer func(saved bool) { humanFriendly = saved }(humanFriendly)
				humanFriendly = false
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}
			c.NoCache = true

			// The mirror path is a local, resolved on every invocation and
			// never written back into dbFlag: see resolveDBPath.
			dbPath, err := resolveDBPath(dbFlag, "zotio")
			if err != nil {
				return err
			}

			// If no specific resources, sync top-level resources
			if len(resources) == 0 {
				resources = defaultSyncResources()
			}
			// Keep live and trashed item state coupled before any cursor mutation
			// or worker scheduling so an items sync can provide local parity.
			resources = normalizeSyncResources(resources)

			// A filtered first pass is refused before any request or write:
			// the check reads the mirror read-only and creates or migrates
			// nothing.
			if err := checkSinceVersionBaseline(cmd.Context(), dbPath, c.Plane(), resources, sinceVersion); err != nil {
				return err
			}

			db, err := store.OpenWithContext(cmd.Context(), dbPath)
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			defer db.Close()

			events := cmd.OutOrStdout()
			if flags.quiet {
				events = quietSyncEvents{w: cmd.ErrOrStderr()}
			}
			// Resolve dependent schema prerequisites before any resource starts.
			// A stale item-type snapshot is a setup failure, not a partial sync.
			dependentPrereqs := make(map[string]dependentSchemaPrerequisite)
			for _, resource := range resources {
				if _, dependent := dependentSchemaSyncResources[resource]; !dependent {
					continue
				}
				prereq, prereqErr := prepareDependentSchemaPrerequisite(
					cmd.Context(),
					syncClientForResource(c, resource),
					db,
					resource,
					full,
				)
				if prereqErr != nil {
					var cardinality *dependentSchemaCardinalityError
					if errors.As(prereqErr, &cardinality) {
						dependentPrereqs[resource] = dependentSchemaPrerequisite{refusal: prereqErr}
						continue
					}
					var unmet *dependentSchemaPreconditionError
					if errors.As(prereqErr, &unmet) {
						return emitPreconditionUnmetWithRemediation(
							cmd.OutOrStdout(),
							flags,
							"sync --resources "+resource,
							preconditionSyncedStore,
							unmet.detail,
							unmet.remediation,
						)
					}
					return classifyAPIError(fmt.Errorf("preparing %s sync: %w", resource, prereqErr), flags)
				}
				dependentPrereqs[resource] = prereq
			}

			// A library replacement forgets checkpoints. Do not start it until
			// the schema prerequisites have passed.
			ctx := context.WithValue(cmd.Context(), syncEventWriterContextKey{}, &syncEventWriter{w: events})
			ctx, err = guardSyncLibrary(ctx, c, db, syncLibraryRun{resources: resources, replace: full && sinceVersion == 0, fulltext: fulltext, dbFlag: dbFlag})
			if err != nil {
				return err
			}

			// restored makes both item passes of any run full ones.
			restored := false
			if sinceVersion == 0 && slices.ContainsFunc(resources, func(r string) bool { return canonicalStoreResource(r) == "items" || r == "items-trash" }) {
				if restored, err = itemLibraryRestored(ctx, c, db); err != nil {
					return err
				}
				if restored {
					if err := forgetFulltextCheckpoint(ctx, db, c.Plane()); err != nil {
						return err
					}
					for _, resource := range []string{"items", "items-trash"} {
						if !slices.Contains(resources, resource) {
							resources = append(resources, resource)
						}
						if !full {
							reportLibraryRestored(ctx, resource)
						}
					}
				}
			}
			fullItems := full || restored

			// --full always starts from page zero. Do not update freshness until
			// a complete pass reaches its terminal page.
			if full {
				for _, resource := range resources {
					if resource == "tags" {
						continue // The tag pass retains snapshot evidence until it starts.
					}
					if err := db.RestartSyncCursorContext(cmd.Context(), resource, ""); err != nil {
						return fmt.Errorf("restarting sync cursor for %s (--full): %w", resource, err)
					}
				}
			}

			if err := prepareSyncItemVersions(ctx, db, c, fullItems, resources...); err != nil {
				return err
			}

			// --latest-only narrows to the first page of each resource
			// ignoring the historical resume cursor. We cap maxPages at 1
			// here rather than re-interpreting it downstream so the rest
			// of the sync loop stays oblivious. Mutually-useful with
			// --since-version: if the user set it, that threshold still wins
			// and we don't short-circuit historical context they asked for.
			headRefresh, itemPages := false, maxPages
			if !cmd.Flags().Changed("max-pages") {
				itemPages = 0 // for a restored library: see the restart in runSyncResourcePass
			}
			if latestOnly {
				if sinceVersion == 0 {
					headRefresh = true
					maxPages = 1
					// Reset the cursor so we start from the head each time;
					// the goal of --latest-only is "refresh the top" not
					// "resume from wherever I left off".
					for _, resource := range resources {
						if resource == "tags" {
							continue // The tag pass starts from zero without dropping evidence.
						}
						existing, _, _, gerr := db.GetSyncStateContext(cmd.Context(), resource)
						if gerr != nil {
							return fmt.Errorf("reading sync cursor for %s (--latest-only): %w", resource, gerr)
						}
						if existing != "" {
							if err := db.RestartSyncCursorContext(cmd.Context(), resource, ""); err != nil {
								return fmt.Errorf("restarting sync cursor for %s (--latest-only): %w", resource, err)
							}
						}
					}
				} else if humanFriendly {
					fmt.Fprintln(os.Stderr, "warning: --latest-only ignored because --since-version is set; --since-version takes precedence")
				}
			}

			// Worker pool: produce resources, N workers consume
			if concurrency < 1 {
				concurrency = 4
			}

			ctx = context.WithValue(ctx, dependentSchemaPrerequisiteContextKey{}, dependentPrereqs)
			if !cmd.Flags().Changed("max-pages") {
				ctx = context.WithValue(ctx, syncDefaultPageCapContextKey{}, true)
			}
			reapTally := &syncReapTally{}
			ctx = context.WithValue(ctx, syncReapTallyContextKey{}, reapTally)
			// On the Web API plane an incremental pass leaves its completion
			// stamp to the deletion step below; the desktop has no /deleted.
			if !full && !isLocalZoteroAPI(c.Plane()) {
				ctx = context.WithValue(ctx, syncDeletionDeferralContextKey{}, true)
			}
			// A run that reads both item states whole keeps the listings its
			// sweeps verified, to drop pending writes for keys in neither.
			fullObservation := &syncFullObservation{}
			if fullItems {
				ctx = context.WithValue(ctx, syncFullObservationContextKey{}, fullObservation)
			}
			ctx, tracker, finishTracking, err := trackSyncRun(ctx, db, resources)
			if err != nil {
				return err
			}
			defer finishTracking()
			if summary != nil {
				// Counts are reported whatever the outcome; Complete is set
				// only on the success path below.
				defer func() {
					summary.Upserted = int(tracker.upserted.Load())
					summary.Deleted = int(tracker.deleted.Load())
				}()
			}
			started := time.Now()
			// Before an empty Web tag snapshot can replace the mirror, it must
			// see item evidence from this run. Keep desktop scheduling as-is.
			postponeTags := !isLocalZoteroAPI(c.Plane()) && slices.Contains(resources, "tags") &&
				(slices.Contains(resources, "items") || slices.Contains(resources, "items-top") ||
					slices.Contains(resources, "items-trash"))
			workerResources := resources
			if postponeTags {
				workerResources = slices.DeleteFunc(slices.Clone(resources), func(r string) bool { return r == "tags" })
			}
			for _, resource := range []string{"items", "items-trash"} {
				if slices.ContainsFunc(resources, func(r string) bool { return canonicalStoreResource(r) == resource }) {
					retireExpiredWrites(ctx, c, db, resource)
					if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
						return err
					}
				}
			}
			ctx = context.WithValue(ctx, itemExpiryDoneKey{}, true)
			last := ""
			if postponeTags {
				last = "tags"
			}
			results := startSyncPool(ctx, workerResources, last, concurrency, func(resource string) syncResult {
				pages := maxPages
				if resource == "tags" && !headRefresh && !cmd.Flags().Changed("max-pages") {
					// A tag snapshot is stored whole or not at all, so the
					// default cap would refuse a large listing every time.
					pages = 0
				}
				fullPass, head := full, headRefresh
				if restored && itemLifecycleSibling(resource) != "" {
					// Under --latest-only too: a head would hide what else changed.
					fullPass, head, pages = true, false, itemPages
				}
				return syncResourcePass(ctx, c, db, resource, sinceVersion, fullPass, pages, concurrency == 1, head)
			})

			var totalSynced int
			var errCount int
			var fullIncompleteResources []string
			var warnCount int
			var incompleteResources []string
			// cleanSync marks the resources whose pass completed without error or
			// access warning. The incremental reconciliation below only acts for
			// those: it needs a successfully observed pass to build on.
			cleanSync := map[string]bool{}
			trashListed, itemsListed := false, false
			var failedResources []string
			var criticalFailed []string
			var warnedResources []string
			var refusedItems []string
			var successCount int
			var degradedResources []string
			deferred := map[string]syncDeferredCheckpoint{}
			for res := range results {
				cleanSync[res.Resource] = res.Err == nil && res.Warn == nil
				if res.Resource == "items-trash" {
					trashListed = cleanSync[res.Resource] && res.Incomplete == ""
				}
				if res.Resource == "items" {
					itemsListed = cleanSync[res.Resource] && res.Incomplete == ""
				}
				if cleanSync[res.Resource] && res.Deferred != nil {
					deferred[res.Resource] = *res.Deferred
				}
				if res.Err != nil {
					detail := fmt.Sprintf("%s: %v", res.Resource, res.Err)
					failedResources = append(failedResources, detail)
					if isCriticalSyncResource(canonicalStoreResource(res.Resource)) {
						criticalFailed = append(criticalFailed, detail)
					} else if ExitCode(res.Err) == 13 {
						degradedResources = append(degradedResources, detail)
					}
					if humanFriendly {
						fmt.Fprintf(os.Stderr, "  %s: error: %s\n", res.Resource, sanitizeErrorForTerminal(res.Err.Error()))
					}
					errCount++
					if full {
						fullIncompleteResources = append(fullIncompleteResources, detail)
					}
				} else if res.Warn != nil {
					detail := fmt.Sprintf("%s: %v", res.Resource, res.Warn)
					warnedResources = append(warnedResources, detail)
					if isCriticalSyncResource(canonicalStoreResource(res.Resource)) {
						refusedItems = append(refusedItems, detail)
					}
					if humanFriendly {
						fmt.Fprintf(os.Stderr, "  %s: warning: %s\n", res.Resource, sanitizeErrorForTerminal(res.Warn.Error()))
					}
					warnCount++
					if full {
						fullIncompleteResources = append(fullIncompleteResources, detail)
					}
				} else if res.Deferred == nil {
					// A deferred pass is counted once its checkpoint commits
					// with the deletion feed below; an unread feed leaves it
					// incomplete instead.
					totalSynced += res.Count
					// --latest-only asked for one page; stopping there is the
					// request, not a shortfall.
					headOnly := headRefresh && (!restored || itemLifecycleSibling(res.Resource) == "")
					if res.Incomplete != "" && !headOnly {
						detail := fmt.Sprintf("%s: %s", res.Resource, res.Incomplete)
						incompleteResources = append(incompleteResources, detail)
						if humanFriendly {
							fmt.Fprintf(os.Stderr, "  %s: incomplete: %s\n", res.Resource, sanitizeErrorForTerminal(res.Incomplete))
						}
						continue
					}
					if humanFriendly {
						fmt.Fprintf(os.Stderr, "  %s: %d synced (done)\n", res.Resource, res.Count)
					}
					successCount++
				}
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The steps below would read the other library's listings as
			// evidence that this mirror's rows are gone.
			if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
				return err
			}

			// Unlike tags, incremental collections and trash need a separate
			// reconciliation step after the resource passes. It warns and
			// keeps the mirror on any problem, never failing the sync.
			reconciliationIncomplete := false
			var purgedWrites []store.UpstreamDeletedWrite
			if !full {
				reaped := reconcileIncrementalSync(ctx, c, db, resources, cleanSync, trashListed)
				purgedWrites = reaped.deletedUpstream
				tracker.addDeleted("items", reaped.itemsReaped)
				tracker.addDeleted("collections", reaped.collectionsReaped)
				tracker.addDeleted("items-trash", reaped.trashReaped)
				recordSyncReaped(ctx, "items", "key_listing", reaped.itemsReaped)
				recordSyncReaped(ctx, "collections", "key_listing", reaped.collectionsReaped)
				recordSyncReaped(ctx, "items-trash", "key_listing", reaped.trashReaped)
				reconciliationIncomplete = reaped.incomplete
			} else if len(fullObservation.heldCollections) > 0 {
				incomplete, err := reapHeldCollections(ctx, c, db, fullObservation.heldCollections, itemsListed)
				reconciliationIncomplete = incomplete
				if err != nil {
					fullIncompleteResources = append(fullIncompleteResources, err.Error())
				}
			}
			if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
				return err
			}
			var moved incrementalReapOutcome
			restoreMovedDescendants(ctx, c, db, &moved)
			reconciliationIncomplete = reconciliationIncomplete || moved.incomplete
			if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
				return err
			}

			// Objects deleted upstream, from the Web API deletion feed. The
			// deferred checkpoints advance only with these reaps; a feed that
			// cannot be read keeps them and leaves the run incomplete.
			deletions := applyUpstreamDeletions(ctx, c, db, deferred)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
				return err
			}
			deletionIncomplete := upstreamDeletionIncomplete(deletions)
			for _, resource := range deletions.committed {
				count := deferred[resource].Count
				if humanFriendly {
					fmt.Fprintf(os.Stderr, "  %s: %d synced (done)\n", resource, count)
				}
				totalSynced += count
				successCount++
			}
			deletedUpstream := append(purgedWrites, deletions.deletedUpstream...)
			if fullItems {
				dropped, settled, dropErr := dropUnlistedPendingWrites(ctx, c, db, fullObservation)
				if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
					return err
				}
				if dropErr != nil {
					// The sweeps left these markers to this step, and the next
					// full pass finds them again.
					dropErr = fmt.Errorf("settling pending writes against both item listings: %w; rerun `%s`", dropErr, syncCommandFor("zotio sync --full"))
					criticalFailed = append(criticalFailed, "items: "+dropErr.Error())
					errCount++
					emitSyncResourceError(ctx, "items", dropErr)
				} else if restored && !settled && itemsListed && trashListed {
					incompleteResources = append(incompleteResources, "items: the items and the trash of a restored library were not both listed whole")
				}
				deletedUpstream = append(deletedUpstream, dropped...)
				if cleanSync["items"] || cleanSync["items-trash"] {
					erased, textErr := reapErasedFulltext(ctx, c, db)
					if textErr != nil {
						reconciliationIncomplete = true
						fmt.Fprintf(os.Stderr, "warning: could not remove the full text of erased attachments: %s\n", sanitizeErrorForTerminal(textErr.Error()))
					}
					tracker.addDeleted("fulltext", erased)
					if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
						return err
					}
					if restored && settled && itemsListed && trashListed && dropErr == nil && textErr == nil {
						if err := db.ResetLibraryVersionContext(ctx, store.ItemsRestoredResource, c.Plane(), 0); err != nil {
							return fmt.Errorf("clearing the restored-library record: %w", err)
						}
					}
				}
			}
			if deletedUpstream == nil {
				deletedUpstream = []store.UpstreamDeletedWrite{}
			}

			// The full-text pass runs after the core resource sync. It keeps a
			// separate checkpoint, so an incomplete fulltext pass must retain
			// that checkpoint for retry without invalidating the core data.
			var fulltextErr error
			if fulltext {
				fulltextErr = syncFulltext(ctx, c, db, full)
			}
			if err := ctx.Err(); err != nil {
				return err
			}

			elapsed := time.Since(started)
			totalResources := len(resources)
			// Rows holding a write the read plane has not reported back yet. Sync
			// preserves them rather than rolling them back, but the gap between
			// the two planes is worth stating: it closes when Zotero syncs down.
			pendingWrites, pendingErr := db.PendingWriteCount()
			if pendingErr != nil {
				pendingWrites = 0
			}
			if humanFriendly {
				if fulltextErr != nil {
					fmt.Fprintf(os.Stderr, "Sync incomplete: fulltext: %s\n", sanitizeErrorForTerminal(fulltextErr.Error()))
				} else if len(degradedResources) > 0 {
					fmt.Fprintf(os.Stderr, "Sync incomplete: %d records across %d resources (%d resource(s) degraded, %.1fs)\n",
						totalSynced, totalResources, len(degradedResources), elapsed.Seconds())
				} else if len(fullIncompleteResources) > 0 {
					fmt.Fprintf(os.Stderr, "Sync incomplete: %d records across %d resources (%d resource(s) incomplete, %.1fs)\n",
						totalSynced, totalResources, len(fullIncompleteResources), elapsed.Seconds())
				} else if len(incompleteResources) > 0 || len(deletionIncomplete) > 0 {
					fmt.Fprintf(os.Stderr, "Sync incomplete: %d records across %d resources (%d resource(s) stopped early, %.1fs)\n",
						totalSynced, totalResources, len(incompleteResources)+len(deletionIncomplete), elapsed.Seconds())
				} else if errCount > 0 {
					fmt.Fprintf(os.Stderr, "Sync incomplete: %d records across %d resources (%d resource(s) failed, %.1fs)\n",
						totalSynced, totalResources, errCount, elapsed.Seconds())
				} else if len(refusedItems) > 0 || (successCount == 0 && warnCount > 0) {
					fmt.Fprintf(os.Stderr, "Sync incomplete: access refused for %d of %d resources (%.1fs)\n",
						warnCount, totalResources, elapsed.Seconds())
				} else if warnCount > 0 {
					fmt.Fprintf(os.Stderr, "Sync complete: %d records across %d resources (%d warned, %.1fs)\n",
						totalSynced, totalResources, warnCount, elapsed.Seconds())
				} else {
					fmt.Fprintf(os.Stderr, "Sync complete: %d records across %d resources (%.1fs)\n",
						totalSynced, totalResources, elapsed.Seconds())
				}
				if pendingWrites > 0 {
					fmt.Fprintf(os.Stderr, "  %d local write(s) not yet confirmed by Zotero; kept in the mirror until it syncs them down\n", pendingWrites)
				}
			} else {
				emitSyncEvent(ctx, struct {
					Event           string                       `json:"event"`
					TotalRecords    int                          `json:"total_records"`
					Resources       int                          `json:"resources"`
					Success         int                          `json:"success"`
					Warned          int                          `json:"warned"`
					Errored         int                          `json:"errored"`
					Incomplete      int                          `json:"incomplete"`
					PendingWrites   int                          `json:"pending_writes"`
					Reaped          map[string]int               `json:"reaped"`
					DeletedUpstream []store.UpstreamDeletedWrite `json:"deleted_upstream"`
					FulltextOK      bool                         `json:"fulltext_ok"`
					DurationMS      int64                        `json:"duration_ms"`
				}{
					Event:           "sync_summary",
					TotalRecords:    totalSynced,
					Resources:       totalResources,
					Success:         successCount,
					Warned:          warnCount,
					Errored:         errCount,
					Incomplete:      len(incompleteResources) + len(deletionIncomplete),
					PendingWrites:   pendingWrites,
					Reaped:          reapTally.snapshot(),
					DeletedUpstream: deletedUpstream,
					FulltextOK:      fulltextErr == nil,
					DurationMS:      elapsed.Milliseconds(),
				})
			}

			// Exit-code policy:
			//   1. any degraded resource           -> exit 13
			//   2. --full + any other incomplete   -> non-zero
			//      incremental pass stopped early  -> exit 13
			//   3. --strict + any error             -> non-zero
			//   4. any critical failure            -> exit 13 regardless of --strict
			//      items, items-top or items-trash refused -> exit 4
			//   5. nothing synced                   -> non-zero (preserves all-failed exits), 4 if all were refused
			//   6. otherwise                        -> exit 0
			if len(criticalFailed) == 0 && (len(refusedItems) > 0 || warnCount == totalResources) {
				// The schema resources answer everybody, so without this a key
				// that lost its access would refresh nothing and exit 0.
				remedy := "check that the API key may read this library (zotio doctor)"
				if isLocalZoteroAPI(c.Plane()) {
					remedy = initLocalAPIRemediation
				}
				return authErr(fmt.Errorf("%d resource(s) skipped due to insufficient access: %s; %s", warnCount, strings.Join(warnedResources, "; "), remedy))
			}
			if fulltextErr != nil {
				return degradedErr(fmt.Errorf("fulltext sync incomplete: %w", fulltextErr))
			}
			if len(criticalFailed) > 0 || len(degradedResources) > 0 {
				var err error
				if len(criticalFailed) > 0 {
					err = fmt.Errorf("%d critical resource(s) failed to sync: %s",
						len(criticalFailed), strings.Join(criticalFailed, "; "))
				}
				if len(degradedResources) > 0 {
					err = errors.Join(err, fmt.Errorf("%d resource(s) produced partial results: %s",
						len(degradedResources), strings.Join(degradedResources, "; ")))
				}
				return degradedErr(err)
			}
			if full && len(fullIncompleteResources) > 0 {
				return fmt.Errorf("%d resource(s) incomplete during full sync: %s",
					len(fullIncompleteResources), strings.Join(fullIncompleteResources, "; "))
			}
			if len(incompleteResources) > 0 {
				// The cursor is saved, so the next run resumes where this one
				// stopped. Exiting 0 here let a truncated first sync pass for a
				// finished mirror.
				return degradedErr(fmt.Errorf("%d resource(s) stopped before the end: %s; rerun `%s` to resume (--max-pages 0 removes the page cap)",
					len(incompleteResources), strings.Join(incompleteResources, "; "), syncCommandFor("zotio sync")))
			}
			if len(deletionIncomplete) > 0 {
				// The checkpoints stayed, so the next run rereads the window.
				return degradedErr(fmt.Errorf("%d resource(s) synced without their upstream deletions: %s; rerun `%s` to retry",
					len(deletionIncomplete), strings.Join(deletionIncomplete, "; "), syncCommandFor("zotio sync")))
			}
			if strict && errCount > 0 {
				return fmt.Errorf("%d resource(s) failed to sync: %s", errCount, strings.Join(failedResources, "; "))
			}
			if successCount == 0 {
				if errCount > 0 {
					return fmt.Errorf("%d resource(s) failed to sync: %s", errCount, strings.Join(failedResources, "; "))
				}
			}
			if summary != nil {
				summary.Complete = errCount == 0 && !reconciliationIncomplete && deletions.err == nil
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&resources, "resources", nil, "Comma-separated resource types to sync (items also syncs items-trash; per-item-type schema resources are explicit and cost one request per item type)")
	cmd.Flags().BoolVar(&full, "full", false, "Full resync (ignore previous checkpoint)")
	cmd.Flags().IntVar(&sinceVersion, "since-version", 0, "Only sync objects modified since this Zotero library version (0 = use stored checkpoint). Needs a completed sync of each selected resource first (exit 9 otherwise). Get versions from a prior sync or 'items list --since-version'. Tags are always read whole.")
	cmd.Flags().IntVar(&concurrency, "concurrency", 4, "Number of parallel sync workers")
	cmd.Flags().StringVar(&dbFlag, "db", "", "Path of zotio's own mirror, not of Zotero's database (default: ~/.local/share/zotio/data.db)")
	cmd.Flags().IntVar(&maxPages, "max-pages", 100, "Maximum data pages per resource (0 = unlimited). The default does not apply to tags, or to the whole listings an incremental sync reads from Zotero 7 to 9. Tag snapshots can use an extra request to confirm the end. An incomplete tag snapshot restarts from the first page.")
	cmd.Flags().BoolVar(&latestOnly, "latest-only", false, "Refresh the head only; reset the resume offset and cap data pages at 1. Keep the previous tag snapshot if the new one does not fit. --since-version takes precedence.")
	cmd.Flags().BoolVar(&strict, "strict", false, "Exit non-zero on any per-resource failure (partial per-item-type schema fan-out always exits 13).")
	cmd.Flags().BoolVar(&fulltext, "fulltext", false, "Also sync PDF full-text content (slower; one request per attachment)")

	return cmd
}

// fulltextPersistChunkSize bounds one fulltext persist batch: each chunk is
// fetched and stored before the next is fetched, so peak memory is one chunk
// and an interrupted pass keeps every chunk it stored.
const fulltextPersistChunkSize = 50

// syncFulltext fetches changed PDF full-text content and stores it as
// fulltext-typed rows so 'items fulltext' and 'search' can read it offline.
// It persists each fetched chunk with its source and fulltext version before
// fetching the next. Incremental retries skip documents already stored at the
// listed version; --full still fetches every document. Version 0 is text that
// Zotero indexed locally and has not synced: it names no content, so such a
// document is fetched on every pass. The pass checkpoint advances only after
// every changed attachment has been fetched and persisted.
func syncFulltext(ctx context.Context, c *client.Client, db *store.Store, full bool) error {
	cursor := 0
	if !full {
		v, gerr := db.GetLibraryVersion("fulltext", c.BaseURL)
		if gerr != nil {
			return fmt.Errorf("reading fulltext checkpoint: %w", gerr)
		}
		cursor = v
	}
	// The /fulltext endpoint returns 400 without `since`, so always send it,
	// including 0 on a full sync.
	params := map[string]string{"since": strconv.Itoa(cursor)}
	body, newVer, err := c.GetWithVersionContext(ctx, "/fulltext", params)
	if err != nil {
		return fmt.Errorf("fetching fulltext index: %w", err)
	}
	var changed map[string]int
	if err := json.Unmarshal(body, &changed); err != nil {
		return fmt.Errorf("parsing fulltext index: %w", err)
	}
	// An empty index is the object {}. JSON null also decodes into a nil map
	// without error, but it is not an answer: treating it as "no change"
	// would save the response's version below and skip the documents it
	// failed to list on every later pass.
	if changed == nil {
		return fmt.Errorf("parsing fulltext index: expected a JSON object, got null")
	}
	if err := omitDeletedFulltextKeys(ctx, db, changed); err != nil {
		return fmt.Errorf("reading deletion markers for fulltext: %w", err)
	}
	if len(changed) > 0 {
		// Read only resume metadata, not PDF text. Versions belong to the
		// read plane; a matching number from another source proves nothing.
		storedVersions := make(map[string]int)
		if !full {
			rows, err := db.QueryContext(ctx, `SELECT metadata.id,
				json_extract(metadata.data, '$.fulltextVersion')
				FROM resources AS metadata JOIN resources AS document
				ON document.resource_type = 'fulltext' AND document.id = metadata.id
				WHERE metadata.resource_type = 'fulltext-versions'
				AND json_extract(metadata.data, '$.source') = ?
				AND json_type(metadata.data, '$.fulltextVersion') = 'integer'`, c.BaseURL)
			if err != nil {
				return fmt.Errorf("reading fulltext resume versions: %w", err)
			}
			for rows.Next() {
				var key string
				var version int
				if err := rows.Scan(&key, &version); err != nil {
					rows.Close()
					return fmt.Errorf("reading fulltext resume version: %w", err)
				}
				if _, listed := changed[key]; listed {
					storedVersions[key] = version
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return fmt.Errorf("reading fulltext resume versions: %w", err)
			}
		}
		keys := make([]string, 0, len(changed))
		for k := range changed {
			// Equality, not order: a local reindex drops a version to 0 and a
			// restored library lists a lower one.
			if stored, ok := storedVersions[k]; ok && changed[k] > 0 && stored == changed[k] {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// The API has no batch fulltext endpoint, so the per-item fetches
		// still fan out, but in bounded chunks that are each persisted
		// before the next chunk is fetched: a Ctrl-C or a failed fetch no
		// longer discards the documents already retrieved, and peak memory
		// is one chunk instead of the whole corpus. Persists run without
		// cancellation so an interrupted pass keeps what it fetched; the
		// version checkpoint below still advances only when every chunk
		// succeeded.
		var failed int
		for start := 0; start < len(keys); start += fulltextPersistChunkSize {
			end := min(start+fulltextPersistChunkSize, len(keys))
			// the API has no batch fulltext endpoint,
			// so the per-item fetches still fan out, but persist them in one
			// keyed transaction per chunk instead of one writeMu-serialized
			// Upsert per item (which caused lock contention and many tiny
			// transactions).
			results, errs := cliutil.FanoutRun(ctx, keys[start:end],
				func(k string) string { return k },
				func(fctx context.Context, k string) (json.RawMessage, error) {
					// url-encode path param to prevent segment injection.
					ft, _, ferr := c.GetWithVersionContext(fctx, "/items/"+url.PathEscape(k)+"/fulltext", nil)
					if ferr != nil {
						return nil, ferr
					}
					// A proxy page stored here would stand for the document
					// until its next version.
					var doc struct {
						Content *string `json:"content"`
					}
					if err := json.Unmarshal(ft, &doc); err != nil || doc.Content == nil {
						return nil, errors.New("the response is not a full-text document")
					}
					return ft, nil
				})
			if len(results) > 0 {
				ids := make([]string, 0, len(results))
				payloads := make([]json.RawMessage, 0, len(results))
				for _, r := range results {
					// Version 0 text is fetched on every pass; unchanged
					// text needs no index rewrite.
					if stored, ok := storedVersions[r.Source]; ok && stored == 0 && changed[r.Source] == 0 {
						old, found, err := db.Fulltext(r.Source)
						if err != nil {
							return fmt.Errorf("reading stored fulltext: %w", err)
						}
						if found && bytes.Equal(old, r.Value) {
							continue
						}
					}
					ids = append(ids, r.Source)
					payloads = append(payloads, r.Value)
				}
				if _, uerr := db.UpsertFulltextContext(context.WithoutCancel(ctx), ids, payloads, c.BaseURL, changed); uerr != nil {
					return fmt.Errorf("persisting fulltext: %w", uerr)
				}
			}
			for _, e := range errs {
				// The index can list a document whose text the plane no
				// longer has. At version 0 it is fetched on every pass, so
				// keep the stored copy instead of failing every run.
				var apiErr *client.APIError
				if changed[e.Source] == 0 && errors.As(e.Err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
					// A copy from another plane cannot stand in for this
					// document. Check its provenance without loading PDF text.
					var found bool
					err := db.QueryRowContext(ctx, `SELECT EXISTS (
						SELECT 1 FROM resources m JOIN resources d
						ON d.resource_type = 'fulltext' AND d.id = m.id
						WHERE m.resource_type = 'fulltext-versions' AND m.id = ?
						AND json_extract(m.data, '$.source') = ?
						AND NOT EXISTS (SELECT 1 FROM pending_writes p WHERE p.id = m.id
							AND p.resource_type IN ('items', 'items-trash') AND p.deleted = 1)
					)`, e.Source, c.BaseURL).Scan(&found)
					if err != nil {
						return fmt.Errorf("checking stored fulltext source: %w", err)
					}
					if found {
						continue
					}
				}
				failed++
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d of %d fulltext fetches failed", failed, len(keys))
		}
	}
	if full {
		if err := db.ResetLibraryVersionContext(ctx, "fulltext", c.BaseURL, newVer); err != nil {
			return fmt.Errorf("persisting fulltext checkpoint: %w", err)
		}
	} else if newVer > cursor {
		if err := db.SaveLibraryVersionContext(ctx, "fulltext", c.BaseURL, newVer); err != nil {
			return fmt.Errorf("persisting fulltext checkpoint: %w", err)
		}
	}
	// The explicit fulltext completion stamp. Rows alone never imply a
	// finished pass (an interrupted first pass leaves rows behind) and a
	// successful empty pass leaves no rows and no version behind, so the
	// stamp also proves completion when no version checkpoint exists.
	if err := db.SaveSyncStateContext(ctx, "fulltext", "", len(changed)); err != nil {
		return fmt.Errorf("persisting fulltext completion: %w", err)
	}
	return nil
}

// Skip fetches even if the stale index lists an attachment whose document
// endpoint no longer serves it. Publication checks again inside its transaction.
func omitDeletedFulltextKeys(ctx context.Context, db *store.Store, changed map[string]int) error {
	if len(changed) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM pending_writes
		WHERE resource_type IN ('items', 'items-trash') AND deleted = 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		delete(changed, key)
	}
	return rows.Err()
}

// schema sync resources use Zotero's global schema API,
// not the library-scoped /users|groups/<id> base used by ordinary resources.
type syncHTTPClient interface {
	GetWithVersion(string, map[string]string) (json.RawMessage, int, error)
	GetWithVersionContext(context.Context, string, map[string]string) (json.RawMessage, int, error)
	RateLimit() float64
	// Plane identifies which Zotero API this client reads from. Version cursors
	// are per-plane, so the checkpoint is stored qualified by it.
	Plane() string
}

type syncHeaderHTTPClient interface {
	GetWithHeaderContext(context.Context, string, map[string]string, string) (json.RawMessage, string, error)
}

// syncVersionHeaderHTTPClient reads one response header together with the
// library version of the same response. Total-Results is completeness
// evidence for the very page it arrives on; a second request for it would
// describe a different snapshot.
type syncVersionHeaderHTTPClient interface {
	GetWithVersionAndHeaderContext(context.Context, string, map[string]string, string) (json.RawMessage, int, string, error)
}

func syncClientForResource(c syncHTTPClient, resource string) syncHTTPClient {
	if !isSchemaSyncResource(resource) {
		return c
	}
	if concrete, ok := c.(*client.Client); ok && concrete != nil {
		return concrete.CloneForRead(stripLibraryPrefix(concrete.BaseURL))
	}
	return c
}

func isSchemaSyncResource(resource string) bool {
	switch resource {
	case "schema", "schema-item-fields", "schema-creator-fields",
		"schema-item-type-fields", "schema-item-type-creator-types":
		return true
	default:
		return false
	}
}

type dependentSchemaSyncSpec struct {
	endpoint string
	// member names the string property every element of the endpoint's array
	// carries: the field or creator type the row exists to list.
	member string
	get    func(*store.Store, string) (json.RawMessage, error)
}

var dependentSchemaSyncResources = map[string]dependentSchemaSyncSpec{
	"schema-item-type-fields": {
		endpoint: "/itemTypeFields",
		member:   "field",
		get:      (*store.Store).SchemaItemTypeFields,
	},
	"schema-item-type-creator-types": {
		endpoint: "/itemTypeCreatorTypes",
		member:   "creatorType",
		get:      (*store.Store).SchemaItemTypeCreatorTypes,
	},
}

// validateDependentSchemaPayload checks one per-item-type payload is the array
// of {member: "..."} objects the endpoint defines. An empty array is valid
// (note and attachment types list no creator types), but JSON null is not:
// it decodes into an empty list without error, so a stored null reads as
// "this item type has no fields" and looks like genuine schema drift.
func validateDependentSchemaPayload(spec dependentSchemaSyncSpec, data json.RawMessage) error {
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return fmt.Errorf("expected a JSON array: %w", err)
	}
	if rows == nil {
		return errors.New("expected a JSON array, got null")
	}
	for i, row := range rows {
		var name string
		if json.Unmarshal(row[spec.member], &name) != nil || name == "" {
			return fmt.Errorf("element %d has no %q string", i, spec.member)
		}
	}
	return nil
}

// FanoutReportErrors joins FanoutRun's ordered per-source failures into one
// error. Callers can persist successful results first, but must not advance
// their checkpoint when this reports a partial failure.
func FanoutReportErrors(errs []cliutil.FanoutError) error {
	if len(errs) == 0 {
		return nil
	}
	report := &fanoutReportError{}
	details := make([]string, 0, len(errs))
	for _, fanoutErr := range errs {
		details = append(details, fmt.Sprintf("%s: %v", fanoutErr.Source, fanoutErr.Err))
		if errors.Is(fanoutErr.Err, context.Canceled) {
			report.canceled = append(report.canceled, fanoutErr.Err)
		}
	}
	report.message = fmt.Sprintf("%d fanout request(s) failed: %s", len(errs), strings.Join(details, "; "))
	return report
}

// fanoutReportError keeps in its chain only the causes that carry a
// cancellation, which give an interrupted run its exit code. The typed code of
// one source, such as a DOI that was not found, is not the code of the run.
type fanoutReportError struct {
	message  string
	canceled []error
}

func (e *fanoutReportError) Error() string   { return e.message }
func (e *fanoutReportError) Unwrap() []error { return e.canceled }

func cachedSchemaItemTypes(db *store.Store) ([]string, error) {
	rows, err := db.SchemaItemTypes()
	if err != nil {
		return nil, err
	}
	itemTypes := make([]string, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		var itemType struct {
			Name string `json:"itemType"`
		}
		if err := json.Unmarshal(row, &itemType); err != nil {
			return nil, fmt.Errorf("decoding cached item type: %w", err)
		}
		if itemType.Name == "" {
			return nil, fmt.Errorf("decoding cached item type: missing itemType")
		}
		if _, exists := seen[itemType.Name]; exists {
			continue
		}
		seen[itemType.Name] = struct{}{}
		itemTypes = append(itemTypes, itemType.Name)
	}
	sort.Strings(itemTypes)
	return itemTypes, nil
}

const (
	maxDependentSchemaItemTypes   = 512
	dependentSchemaWriteChunkSize = 4
)

type dependentSchemaPrerequisite struct {
	itemTypes     []string
	schemaVersion string
	canSkip       bool
	refusal       error
}

type dependentSchemaPrerequisiteContextKey struct{}

type dependentSchemaPreconditionError struct {
	detail      string
	remediation []string
}

func (e *dependentSchemaPreconditionError) Error() string { return e.detail }

type dependentSchemaCardinalityError struct {
	count int
}

func (e *dependentSchemaCardinalityError) Error() string {
	return fmt.Sprintf(
		"cached item-type count %d exceeds the safety ceiling of %d; refusing per-item-type fan-out",
		e.count,
		maxDependentSchemaItemTypes,
	)
}

func newDependentSchemaPrecondition(resource, detail string) error {
	return &dependentSchemaPreconditionError{
		detail: detail,
		remediation: []string{
			"Run 'zotio sync --resources schema' to refresh the live item-type schema.",
			"Retry 'zotio sync --resources " + resource + "'.",
		},
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// prepareDependentSchemaPrerequisite verifies that the cached /itemTypes
// dependency still represents the live schema before a dependent resource can
// skip or fan out. A missing schema-version header disables the skip. It never
// makes an unverifiable cache look current.
func prepareDependentSchemaPrerequisite(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, full bool) (dependentSchemaPrerequisite, error) {
	itemTypes, err := cachedSchemaItemTypes(db)
	if err != nil {
		return dependentSchemaPrerequisite{}, fmt.Errorf("reading cached item types: %w", err)
	}
	if len(itemTypes) == 0 {
		return dependentSchemaPrerequisite{}, newDependentSchemaPrecondition(
			resource,
			"the cached item-type list is empty",
		)
	}
	if len(itemTypes) > maxDependentSchemaItemTypes {
		return dependentSchemaPrerequisite{}, &dependentSchemaCardinalityError{count: len(itemTypes)}
	}

	schemaVersion, err := db.ZoteroSchemaVersion("schema")
	if err != nil {
		return dependentSchemaPrerequisite{}, fmt.Errorf("reading cached Zotero schema version: %w", err)
	}
	cachedVersion, err := db.ZoteroSchemaVersion(resource)
	if err != nil {
		return dependentSchemaPrerequisite{}, fmt.Errorf("reading %s schema checkpoint: %w", resource, err)
	}

	liveVersion := ""
	liveVerified := false
	if headerClient, ok := c.(syncHeaderHTTPClient); ok {
		body, version, err := headerClient.GetWithHeaderContext(ctx, "/itemTypes", nil, "Zotero-Schema-Version")
		if err != nil {
			return dependentSchemaPrerequisite{}, fmt.Errorf("probing live Zotero schema version: %w", err)
		}
		liveItemTypes, err := decodeSchemaList(body, "/itemTypes", "itemType")
		if err != nil {
			return dependentSchemaPrerequisite{}, err
		}
		if !sameStrings(liveItemTypes, itemTypes) {
			return dependentSchemaPrerequisite{}, newDependentSchemaPrecondition(
				resource,
				fmt.Sprintf("the cached item-type list differs from the live /itemTypes list (cached %d, live %d)", len(itemTypes), len(liveItemTypes)),
			)
		}
		liveVersion = version
		liveVerified = liveVersion != "" && schemaVersion != "" && liveVersion == schemaVersion
		if liveVersion != "" && liveVersion != schemaVersion {
			return dependentSchemaPrerequisite{}, newDependentSchemaPrecondition(
				resource,
				fmt.Sprintf("the cached item-type schema is stale (live version %q, cached version %q)", liveVersion, schemaVersion),
			)
		}
	}

	return dependentSchemaPrerequisite{
		itemTypes:     itemTypes,
		schemaVersion: schemaVersion,
		canSkip:       !full && liveVerified && cachedVersion == schemaVersion,
	}, nil
}

func dependentSchemaPrerequisiteFromContext(ctx context.Context, resource string) (dependentSchemaPrerequisite, bool) {
	prereqs, _ := ctx.Value(dependentSchemaPrerequisiteContextKey{}).(map[string]dependentSchemaPrerequisite)
	prereq, ok := prereqs[resource]
	return prereq, ok
}

// dependentSchemaCacheComplete reports whether every item type has a cached
// row that is a valid payload. A row that merely exists is not enough: a
// payload stored before validation (a null from a transient bad response)
// must make the cache incomplete so the next ordinary sync refetches it,
// instead of the current-looking schema version vouching for it forever.
func dependentSchemaCacheComplete(db *store.Store, spec dependentSchemaSyncSpec, itemTypes []string) (bool, error) {
	for _, itemType := range itemTypes {
		row, err := spec.get(db, itemType)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if validateDependentSchemaPayload(spec, row) != nil {
			return false, nil
		}
	}
	return true, nil
}

func syncDependentSchemaResource(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, full bool, started time.Time) syncResult {
	spec := dependentSchemaSyncResources[resource]
	fail := func(err error, count int) syncResult {
		return syncResult{Resource: resource, Count: count, Err: err, Duration: time.Since(started)}
	}

	prereq, ok := dependentSchemaPrerequisiteFromContext(ctx, resource)
	if !ok {
		var err error
		prereq, err = prepareDependentSchemaPrerequisite(ctx, c, db, resource, full)
		if err != nil {
			var unmet *dependentSchemaPreconditionError
			if errors.As(err, &unmet) {
				err = preconditionErr(err)
			}
			return fail(err, 0)
		}
	}
	if prereq.refusal != nil {
		return fail(prereq.refusal, 0)
	}
	if prereq.canSkip {
		complete, err := dependentSchemaCacheComplete(db, spec, prereq.itemTypes)
		if err != nil {
			return fail(fmt.Errorf("checking %s cache: %w", resource, err), 0)
		}
		if complete {
			if err := db.SaveSyncStateContext(ctx, resource, "", 0); err != nil {
				return fail(fmt.Errorf("persisting sync checkpoint: %w", err), 0)
			}
			if !humanFriendly {
				emitSyncEvent(ctx, struct {
					Event      string `json:"event"`
					Resource   string `json:"resource"`
					Total      int    `json:"total"`
					DurationMS int64  `json:"duration_ms"`
				}{
					Event:      "sync_complete",
					Resource:   resource,
					Total:      0,
					DurationMS: time.Since(started).Milliseconds(),
				})
			}
			return syncResult{Resource: resource, Duration: time.Since(started)}
		}
	}

	totalFetched := 0
	fanoutErrs := make([]cliutil.FanoutError, 0)
	for start := 0; start < len(prereq.itemTypes); start += dependentSchemaWriteChunkSize {
		end := min(start+dependentSchemaWriteChunkSize, len(prereq.itemTypes))
		results, chunkErrs := cliutil.FanoutRun(ctx, prereq.itemTypes[start:end],
			func(itemType string) string { return itemType },
			func(fctx context.Context, itemType string) (json.RawMessage, error) {
				data, _, err := c.GetWithVersionContext(fctx, spec.endpoint, map[string]string{"itemType": itemType})
				if err != nil {
					return nil, err
				}
				// Validate before anything is stored or stamped current: a
				// malformed 200 must fail this item type, not poison its row.
				if verr := validateDependentSchemaPayload(spec, data); verr != nil {
					return nil, fmt.Errorf("%s?itemType=%s: %w", spec.endpoint, itemType, verr)
				}
				return data, nil
			})
		fanoutErrs = append(fanoutErrs, chunkErrs...)

		if len(results) == 0 {
			continue
		}
		ids := make([]string, 0, len(results))
		payloads := make([]json.RawMessage, 0, len(results))
		for _, result := range results {
			ids = append(ids, result.Source)
			payloads = append(payloads, result.Value)
		}
		rowRefs := func() []syncRowRef {
			refs := make([]syncRowRef, len(ids))
			for i, id := range ids {
				refs[i] = syncRowRef{resource: resource, id: id}
			}
			return refs
		}
		if err := trackSyncRowChanges(ctx, db, rowRefs, func(ctx context.Context) error {
			_, uerr := db.UpsertKeyedContext(ctx, resource, ids, payloads)
			return uerr
		}); err != nil {
			return fail(fmt.Errorf("persisting %s rows: %w", resource, err), totalFetched)
		}
		totalFetched += len(results)
	}
	if err := FanoutReportErrors(fanoutErrs); err != nil {
		if totalFetched > 0 {
			return fail(degradedErr(err), totalFetched)
		}
		return fail(err, 0)
	}

	seen := make(map[string]bool, len(prereq.itemTypes))
	for _, itemType := range prereq.itemTypes {
		seen[itemType] = true
	}
	reaped, err := db.SweepMissingContext(ctx, resource, seen)
	if err != nil {
		return fail(fmt.Errorf("reaping stale %s rows: %w", resource, err), totalFetched)
	}
	syncChangeTrackerFrom(ctx).addDeleted(resource, reaped)
	if prereq.schemaVersion != "" {
		if err := db.SaveZoteroSchemaVersionContext(ctx, resource, prereq.schemaVersion); err != nil {
			return fail(fmt.Errorf("persisting %s schema checkpoint: %w", resource, err), totalFetched)
		}
	}
	if err := db.SaveSyncStateContext(ctx, resource, "", totalFetched); err != nil {
		return fail(fmt.Errorf("persisting sync checkpoint: %w", err), totalFetched)
	}
	if !humanFriendly {
		emitSyncEvent(ctx, struct {
			Event      string `json:"event"`
			Resource   string `json:"resource"`
			Total      int    `json:"total"`
			DurationMS int64  `json:"duration_ms"`
		}{
			Event:      "sync_complete",
			Resource:   resource,
			Total:      totalFetched,
			DurationMS: time.Since(started).Milliseconds(),
		})
	}
	return syncResult{Resource: resource, Count: totalFetched, Duration: time.Since(started)}
}

type syncCursorProvenance struct {
	Plane string `json:"plane"`
	Mode  string `json:"mode"`
	Since int    `json:"since"`
	// Watermark is the library version the pass's FIRST response reported
	// (0 when the plane reports none). It travels with the resume cursor
	// because the pass's final checkpoint is that version: the skipped prefix
	// was read at it, and a resumed suffix read at a newer version must not
	// stand in for it. nil marks a cursor written before the watermark was
	// persisted, whose pass version is unknown.
	Watermark *int `json:"watermark,omitempty"`
	// Total is the listing size that gave the cursor its offset. A missing
	// total cannot establish that a resumed suffix still follows its prefix.
	Total *int `json:"total_results,omitempty"`
	// ListingVersion is the first response's Last-Modified-Version header.
	// Object versions cannot establish an unchanged listing, and a restart
	// can observe a newer listing while retaining the original watermark.
	ListingVersion int `json:"listing_version,omitempty"`
	// A server can reject the dateAdded sort. Its default order need not
	// put the same keys on each side of a saved offset.
	DateAdded *bool `json:"date_added"`
}

// syncCursorScope records the request, checkpoint watermark, and listing
// identity that produced a resume offset.
func syncCursorScope(plane string, full bool, since, watermark, listingVersion int, totals pageTotals, dateAdded bool) string {
	mode := "incremental"
	if full {
		mode = "full"
	}
	scope := syncCursorProvenance{Plane: plane, Mode: mode, Since: since, Watermark: &watermark, ListingVersion: listingVersion, DateAdded: &dateAdded}
	if totals.verified() {
		scope.Total = &totals.total
	}
	data, _ := json.Marshal(scope)
	return string(data)
}

// resumableSyncProvenance accepts only a matching request with a known pass
// watermark and listing total. Older cursors restart from the checkpoint.
func resumableSyncProvenance(saved, plane string, full bool, since int) (syncCursorProvenance, bool) {
	var got syncCursorProvenance
	if json.Unmarshal([]byte(saved), &got) != nil || got.Watermark == nil || got.Total == nil || *got.Total < 0 || got.DateAdded == nil {
		return syncCursorProvenance{}, false
	}
	mode := "incremental"
	if full {
		mode = "full"
	}
	if got.Plane != plane || got.Mode != mode || got.Since != since {
		return syncCursorProvenance{}, false
	}
	return got, true
}

// syncRequestObservesEveryObject reports whether one page request could witness
// every object of its resource, i.e. whether the response's absences mean
// "deleted" rather than "filtered out".
//
// Default-deny by design. Pagination selects slices and ordering selects their
// order; neither excludes objects. Other parameters can narrow the listing,
// so they disable the sweep, including parameters that do not exist yet.
//
// That inversion is deliberate. The predicate this replaced was the `full`
// flag, which names the user's intent and stopped tracking reality the moment
// `--full --since N` became expressible: full stayed true while every request
// carried a since filter, and the sweep reaped almost the whole mirror. A new
// narrowing param now disables the sweep on its own, and a genuinely
// non-narrowing one has to be added here, next to this reasoning.
func syncRequestObservesEveryObject(params map[string]string, limitParam, cursorParam string) bool {
	for key := range params {
		switch key {
		case limitParam, cursorParam:
			// Pagination only: a completed pass covers every page.
		case "sort", "direction":
			// Ordering moves no object out of the result set.
		default:
			return false
		}
	}
	return true
}

// prepareSyncItemVersions invalidates both sides of item lifecycle arbitration
// before either side can publish. An unscheduled side can still supply the
// opposite row, so its versions must also belong to the current plane.
func prepareSyncItemVersions(ctx context.Context, db *store.Store, c syncHTTPClient, full bool, resources ...string) error {
	var live, trash bool
	for _, resource := range resources {
		switch canonicalStoreResource(resource) {
		case "items":
			live = true
		case "items-trash":
			trash = true
		}
	}
	if live || trash {
		conflicts, err := db.ConflictingCascadesContext(ctx)
		if err != nil {
			return fmt.Errorf("checking for moved children: %w", err)
		}
		for key, parent := range conflicts {
			raw, err := readOneByKey(ctx, c, "/items", key)
			if err != nil {
				return fmt.Errorf("checking the parent of %s: %w", key, err)
			}
			if movedFrom(raw, parent) {
				if err := db.ReviveMovedItem(ctx, key); err != nil {
					return err
				}
			}
		}
		if err := db.PrepareItemSyncVersionsContext(ctx, c.Plane(), full && live, full && trash); err != nil {
			return fmt.Errorf("preparing item sync versions: %w", err)
		}
	}
	return nil
}

// desktopTagPageLimit asks the desktop, which sets no page maximum, for the
// whole tag listing at once.
const desktopTagPageLimit = 1_000_000

// unmirroredRows returns the rows the mirror does not hold byte for byte.
func unmirroredRows(ctx context.Context, db *store.Store, resource string, rows []json.RawMessage) ([]json.RawMessage, error) {
	mirrored, err := db.ListContext(ctx, resource, 0)
	if err != nil {
		return nil, fmt.Errorf("reading mirrored %s: %w", resource, err)
	}
	held := make(map[string]struct{}, len(mirrored))
	for _, row := range mirrored {
		held[string(row)] = struct{}{}
	}
	return slices.DeleteFunc(slices.Clone(rows), func(row json.RawMessage) bool {
		_, ok := held[string(row)]
		return ok
	}), nil
}

// syncResource runs a standalone pass. The command prepares its item passes
// together instead, before any of its workers start. On the Web API plane an
// incremental pass commits its checkpoint only with the deletion feed that
// covers its window, exactly as the command does.
func syncResource(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, sinceVersion int, full bool, maxPages int, inlineProgress bool) syncResult {
	ctx, err := guardSyncLibrary(ctx, c, db, syncLibraryRun{resources: []string{resource}, replace: full && sinceVersion == 0})
	if err != nil {
		return syncResult{Resource: resource, Err: err}
	}
	if err := prepareSyncItemVersions(ctx, db, c, full, resource); err != nil {
		return syncResult{Resource: resource, Err: err}
	}
	ctx, _, finishTracking, err := trackSyncRun(ctx, db, []string{resource})
	if err != nil {
		return syncResult{Resource: resource, Err: err}
	}
	defer finishTracking()
	if !full && !isLocalZoteroAPI(c.Plane()) {
		ctx = context.WithValue(ctx, syncDeletionDeferralContextKey{}, true)
	}
	res := syncResourcePass(ctx, c, db, resource, sinceVersion, full, maxPages, inlineProgress, false)
	if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
		res.Err = err
		return res
	}
	if res.Deferred == nil || res.Err != nil {
		return res
	}
	deletions := applyUpstreamDeletions(ctx, c, db, map[string]syncDeferredCheckpoint{resource: *res.Deferred})
	res.Deferred = nil
	if err := ctx.Err(); err != nil {
		res.Err = err
	} else if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
		res.Err = err
	} else if deletions.err != nil {
		res.Incomplete = strings.Join(upstreamDeletionIncomplete(deletions), "; ")
	}
	return res
}

// syncResourcePass runs one resource pass and reports its failure, if any.
func syncResourcePass(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, sinceVersion int, full bool, maxPages int, inlineProgress, headRefresh bool) syncResult {
	res := runSyncResourcePass(ctx, c, db, resource, sinceVersion, full, maxPages, inlineProgress, headRefresh)
	if res.Err != nil {
		emitSyncResourceError(ctx, resource, res.Err)
	}
	return res
}

// runSyncResourcePass handles one complete or resumable paginated resource pass.
// Resumption requires exact plane, mode, and since-filter provenance.
func runSyncResourcePass(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, sinceVersion int, full bool, maxPages int, inlineProgress, headRefresh bool) syncResult {
	started := time.Now()

	if !humanFriendly {
		emitSyncEvent(ctx, struct {
			Event    string `json:"event"`
			Resource string `json:"resource"`
		}{
			Event:    "sync_start",
			Resource: resource,
		})
	}

	if _, dependent := dependentSchemaSyncResources[resource]; dependent {
		return syncDependentSchemaResource(ctx, syncClientForResource(c, resource), db, resource, full, started)
	}

	path, err := syncResourcePath(resource)
	if err != nil {
		return syncResult{Resource: resource, Err: err, Duration: time.Since(started)}
	}
	// schema resources are global, so their page GETs
	// must use a client whose base URL has the library segment stripped.
	requestClient := syncClientForResource(c, resource)

	// The effective filter must be known before a saved cursor can be trusted.
	// A cursor from another plane, mode, or since checkpoint starts at page zero.
	existingCursor := ""
	pageSize := determinePaginationDefaults()
	if resource == "tags" && isLocalZoteroAPI(c.Plane()) {
		// Desktop tags carry no version, so a since filter drops every one of
		// them. Each pass reads the whole listing in one response, which also
		// shows the tags that are gone (ADR 0010).
		full, sinceVersion, pageSize.limit = true, 0, desktopTagPageLimit
	}

	// Determine the since value: an explicit --since version wins; otherwise use
	// the stored Last-Modified-Version checkpoint for incremental sync (skipped
	// on --full). Zotero's `since` is an integer library version, not a timestamp.
	sinceParam := determineSinceParam()
	effectiveSince := sinceVersion
	// storedVersion is the checkpoint this pass would advance; the deletion
	// feed must cover the window from it (sync_deleted.go).
	storedVersion := 0
	if !full {
		v, versionErr := db.GetLibraryVersion(resource, c.Plane())
		if versionErr != nil {
			return syncResult{Resource: resource, Err: fmt.Errorf("reading library-version checkpoint for %s: %w", resource, versionErr), Duration: time.Since(started)}
		}
		storedVersion = v
		if effectiveSince == 0 && v > 0 {
			effectiveSince = v
		}
	}
	// An interrupted full pass may have stripped versions even from rows
	// that the stored checkpoint would skip. Keep the checkpoint for the
	// deletion feed, but read the affected listing from the beginning.
	var reload bool
	if itemLifecycleSibling(resource) != "" && !full && sinceVersion == 0 && !headRefresh {
		owed, err := db.GetLibraryVersion("reload:"+resource, c.Plane())
		if err != nil {
			return syncResult{Resource: resource, Err: fmt.Errorf("checking item version reload: %w", err), Duration: time.Since(started)}
		}
		reload = owed != 0
	}
	// An explicit --since-version and a --latest-only head keep their filters.
	readAll := reload || (!full && sinceVersion == 0 && !headRefresh && storedVersion > 0 &&
		desktopSinceMissesLocalChanges(ctx, requestClient, resource))
	if readAll {
		effectiveSince = 0
		if ctx.Value(syncDefaultPageCapContextKey{}) != nil {
			// The default cap would stop every run of a large library.
			maxPages = 0
		}
	}
	tagHeaderClient, canReadTagHeaders := requestClient.(syncVersionHeaderHTTPClient)
	tagListing := resource == "tags"
	if tagListing && canReadTagHeaders {
		snapshotVersion, unfinished, err := db.TagSnapshotCheckpointContext(ctx, c.Plane())
		if err != nil {
			return failTagSnapshot(ctx, db, err, started)
		}
		// Existing evidence lets us skip an unchanged snapshot without ever
		// asking a tag-version since question. Use an unfiltered first page
		// for an explicit threshold or when bootstrapping an older checkpoint.
		if snapshotVersion > 0 || (effectiveSince > 0 && !isLocalZoteroAPI(c.Plane())) {
			limit := pageSize.limit
			if snapshotVersion > 0 && !unfinished && !full && sinceVersion == 0 && !headRefresh {
				limit = 1
			}
			first, err := fetchTagSyncPage(ctx, tagHeaderClient, path, 0, limit)
			if err != nil {
				if warning, ok := isSyncAccessWarning(err); ok {
					if !humanFriendly {
						emitSyncEvent(ctx, map[string]any{"event": "sync_warning", "resource": resource, "status": warning.Status, "reason": warning.Reason, "message": warning.Message})
					}
					return syncResult{Resource: resource, Warn: fmt.Errorf("skipped %s: %s", resource, warning.Reason), Duration: time.Since(started)}
				}
				return failTagSnapshot(ctx, db, err, started)
			}
			if zeroTagTotal(first.total) {
				if limit == 1 {
					if first.version == snapshotVersion {
						rows, err := decodeListPage[json.RawMessage](first.body, "tag version probe")
						if err == nil {
							err = validateTagRows(rows, 0, nil)
						}
						if err != nil {
							return failTagSnapshot(ctx, db, err, started)
						}
						if err := db.ConfirmTagSnapshotContext(ctx); err != nil {
							return failTagSnapshot(ctx, db, err, started)
						}
						return completeTagSnapshot(ctx, 0, started)
					}
					first, err = fetchTagSyncPage(ctx, tagHeaderClient, path, 0, pageSize.limit)
					if err != nil {
						return failTagSnapshot(ctx, db, err, started)
					}
				}
				if zeroTagTotal(first.total) {
					return syncTagSnapshot(ctx, tagHeaderClient, db, c.Plane(), path, first, pageSize.limit, maxPages, headRefresh, started)
				}
			}
		}
	}
	storeResource := canonicalStoreResource(resource)
	itemResource := isCriticalSyncResource(storeResource)
	// The item pair already invalidated versions together. Resetting here
	// would leave the first worker free to arbitrate against stale versions.
	clearVersions := false
	if !itemResource {
		clearVersions = full
		if !clearVersions {
			planeChanged, planeErr := db.PlaneChanged(storeResource, c.Plane())
			if planeErr == nil && planeChanged && resource != storeResource {
				// An alias pass stamps its own name only.
				planeChanged, planeErr = db.PlaneChanged(resource, c.Plane())
			}
			if planeErr != nil {
				return syncResult{Resource: resource, Err: fmt.Errorf("checking cursor plane for %s: %w", resource, planeErr), Duration: time.Since(started)}
			}
			clearVersions = planeChanged
		}
		if clearVersions && !tagListing {
			if clearErr := db.ClearResourceVersionsContext(ctx, storeResource); clearErr != nil {
				return syncResult{Resource: resource, Err: fmt.Errorf("clearing stale-plane versions for %s: %w", resource, clearErr), Duration: time.Since(started)}
			}
		}
	}
	// versionFixed pins libraryVersion to a resumed pass's original
	// watermark: no response of the resumed suffix may replace it.
	libraryVersion := 0
	versionFixed := false
	var resumeTotal *int
	stableOrder := (full || readAll) && itemResource
	listingVersion := 0
	listingVersionFixed := false
	listingVersionStable := true
	pagesObserved := 0
	// An uncapped whole listing starts over after a stop: a local edit to a
	// page already read changes neither the total nor the version of Zotero 7
	// to 9 that a resume checks. Only a page cap needs the saved offset.
	if !full && (!readAll || maxPages > 0) && (!tagListing || !headRefresh) {
		savedCursor, savedScope, _, _, stateErr := db.GetSyncResumeStateContext(ctx, resource)
		if stateErr != nil {
			return syncResult{Resource: resource, Err: fmt.Errorf("reading sync cursor for %s: %w", resource, stateErr), Duration: time.Since(started)}
		}
		if provenance, ok := resumableSyncProvenance(savedScope, c.Plane(), full, effectiveSince); savedCursor != "" && ok {
			existingCursor = savedCursor
			libraryVersion = *provenance.Watermark
			if savedCursor != "0" {
				resumeTotal = provenance.Total
				stableOrder = *provenance.DateAdded
				listingVersion = provenance.ListingVersion
				listingVersionFixed = true
			}
			versionFixed = true
		}
	}
	// resumed is set while the pass reads only the suffix of an earlier
	// process's walk.
	resumed := resumeTotal != nil
	if existingCursor == "" {
		if restartErr := db.RestartSyncCursorContext(ctx, resource, ""); restartErr != nil {
			return syncResult{Resource: resource, Err: fmt.Errorf("starting sync pass for %s: %w", resource, restartErr), Duration: time.Since(started)}
		}
	}
	zoteroSchemaVersion := ""

	cursor := existingCursor

	var progressCount int64
	pagesFetched := 0
	var totalCount, consumedTotal, extractFailureTotal int
	// Keep the JSON anomaly names and fields for scripts. A malformed
	// page now fails before any row lands, even if only one key is missing.
	anomalyEmitted := false
	reportPageAnomaly := func(consumed, stored, missing int) {
		if humanFriendly {
			return
		}
		event := map[string]any{"event": "sync_anomaly", "resource": resource, "consumed": consumed, "stored": stored}
		if missing > 0 && missing < consumed {
			if anomalyEmitted {
				return
			}
			event["reason"] = "primary_key_unresolved"
			event["count"] = missing
		} else {
			event["reason"] = "all_items_failed_id_extraction"
		}
		emitSyncEvent(ctx, event)
		anomalyEmitted = true
	}
	// stateCount is the count the sync state records; above zero it moves
	// last_changed_at. A whole listing brings every row back on every run, so
	// it records the rows it changed instead of the rows it read.
	tracker := syncChangeTrackerFrom(ctx)
	changedBefore := tracker.changedRows(storeResource)
	stateCount := func() int {
		if tracker != nil && (full || readAll) {
			return tracker.changedRows(storeResource) - changedBefore
		}
		return totalCount
	}
	completedNaturally := false
	incompleteReason := ""

	// Age-driven pending-write bookkeeping, before fetching anything: retire
	// field-change markers past their TTL, and warn about deletion markers past
	// theirs without retiring them (a delete the write plane confirmed is not
	// something a clock may overrule — see checkPendingWriteAges).
	//
	// Unconditional, and deliberately not folded into reconcilePendingWrites or
	// into the SweepMissing block below. Both of those only ever see keys a
	// fetched page contained, and a marker guards precisely the row the read
	// plane is NOT reporting yet: a sync with nothing changed returns an empty
	// page, breaks out at the `len(items) == 0` check below before
	// upsertResourceBatch, and never reaches the reconciliation at all. That is
	// the common case on a quiet installation, not an edge, so a marker aged
	// only against page members never aged at all. Do not tidy this call back
	// into the reconciliation; it would read as correct and do nothing.
	//
	// Before the loop rather than after it, because an expired field marker
	// must not hold the mirror against this pass too: the reconciliation below
	// must see a marker set already free of expired entries, so the row the
	// read plane reports lands now instead of one sync later.
	//
	// It never confirms. Absence from a pass is not evidence the write landed,
	// so confirmation stays with the SweepMissing call below and its
	// total-observation precondition.
	checkPendingWriteAges(ctx, requestClient, db, storeResource)
	if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
		return syncResult{Resource: resource, Err: err, Duration: time.Since(started)}
	}
	if err := ctx.Err(); err != nil {
		return syncResult{Resource: resource, Err: err, Duration: time.Since(started)}
	}

	// Keys the walk reported: the evidence for the sweep, and what a moved
	// listing is compared against (sync_moved.go).
	seenKeys := map[string]bool{}
	keyParam := listingKeyParam(resource)
	// observedEveryObject reports whether every request in this pass could
	// witness the resource's WHOLE key set, which is what the sweep needs and
	// what the `full` flag does not establish. See syncRequestObservesEveryObject.
	// ANDed across pages: one narrowed request is enough to make the pass's
	// absences meaningless.
	observedEveryObject := true
	// totals judges every page against the server's own Total-Results, so a
	// short page counts as the end of the listing only when the server
	// agrees. See pageTotals.
	var totals pageTotals
	// Item edits change dateModified/version but not dateAdded. Both Zotero
	// planes support this ordering; other resources need a one-page snapshot
	// before their walk can justify a sweep.
	stableOrderSupported := true
	failPass := func(err error) syncResult {
		// Any rejected listing leaves an unfinished pass. Discard the offset
		// without clearing that fact: the first pass may have stored only a
		// prefix, which import, health, and PRISMA must not treat as complete.
		scope := syncCursorScope(c.Plane(), full, effectiveSince, libraryVersion, listingVersion, totals, stableOrder)
		if restartErr := db.RestartSyncCursorContext(ctx, resource, scope); restartErr != nil {
			err = errors.Join(err, fmt.Errorf("restarting rejected sync pass: %w", restartErr))
		}
		return syncResult{Resource: resource, Count: totalCount, Err: err, Duration: time.Since(started)}
	}
	// Later pages are read ahead, but this loop still receives every page one
	// at a time in offset order and judges it as before (page_readahead.go).
	var readahead *pageReadahead
	if totalClient, ok := requestClient.(syncVersionHeaderHTTPClient); ok {
		// --max-pages ends the walk early; nothing past it is read ahead.
		end := pageCapEnd(cursor, maxPages, pageSize.limit)
		readahead = newOffsetReadahead(ctx, c.Plane(), path, end, func(ctx context.Context, params map[string]string) livePage {
			data, version, total, err := totalClient.GetWithVersionAndHeaderContext(ctx, path, params, "Total-Results")
			return livePage{body: data, version: version, total: total, err: err}
		})
		defer readahead.close()
	}
	for {
		params := map[string]string{}

		// Set page size
		params[pageSize.limitParam] = strconv.Itoa(pageSize.limit)

		// Set cursor for resume
		if cursor != "" {
			params[pageSize.cursorParam] = cursor
		} else if pageSize.cursorParam == "start" {
			params[pageSize.cursorParam] = "0"
		}

		// Set since filter (integer Zotero library version)
		if effectiveSince > 0 {
			params[sinceParam] = strconv.Itoa(effectiveSince)
		}
		if stableOrder {
			params["sort"] = "dateAdded"
			params["direction"] = "asc"
		}

		// Evaluate the request as SENT, not the flags that produced it: the
		// sweep's correctness depends on what the plane was actually asked for.
		if !syncRequestObservesEveryObject(params, pageSize.limitParam, pageSize.cursorParam) {
			observedEveryObject = false
		}

		var data json.RawMessage
		var respVersion int
		var totalHeader string
		var err error
		if resource == "schema" {
			if headerClient, ok := requestClient.(syncHeaderHTTPClient); ok {
				var pageSchemaVersion string
				data, pageSchemaVersion, err = headerClient.GetWithHeaderContext(ctx, path, params, "Zotero-Schema-Version")
				if zoteroSchemaVersion == "" {
					zoteroSchemaVersion = pageSchemaVersion
				}
			} else {
				data, respVersion, err = requestClient.GetWithVersionContext(ctx, path, params)
			}
		} else if readahead != nil {
			resp := readahead.get(params)
			data, respVersion, totalHeader, err = resp.body, resp.version, resp.total, resp.err
		} else {
			data, respVersion, err = requestClient.GetWithVersionContext(ctx, path, params)
		}
		if err != nil {
			var apiErr *client.APIError
			if stableOrder && pagesFetched == 0 && errors.As(err, &apiErr) && apiErr.StatusCode == 400 {
				if resumed {
					return failPass(fmt.Errorf("cannot resume %s without the original dateAdded order: %w", resource, err))
				}
				// An older plane may reject the stable sort. Re-fetch without
				// it, but never use that walk as deletion evidence.
				stableOrder = false
				stableOrderSupported = false
				continue
			}
			if w, ok := isSyncAccessWarning(err); ok {
				if !humanFriendly {
					emitSyncEvent(ctx, struct {
						Event    string `json:"event"`
						Resource string `json:"resource"`
						Status   int    `json:"status"`
						Reason   string `json:"reason"`
						Message  string `json:"message"`
					}{
						Event:    "sync_warning",
						Resource: resource,
						Status:   w.Status,
						Reason:   w.Reason,
						Message:  w.Message,
					})
				}
				return syncResult{Resource: resource, Count: totalCount, Warn: fmt.Errorf("skipped %s: %s", resource, w.Reason), Duration: time.Since(started)}
			}
			return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("fetching %s: %w", resource, err), Duration: time.Since(started)}
		}
		// Pin the pass to its first response, including after a resume offset
		// is discarded: restarting must not advance beyond its original prefix.
		if !versionFixed && libraryVersion == 0 && respVersion > 0 {
			libraryVersion = respVersion
		}
		if resumeTotal != nil {
			total, present, totalErr := parseTotalResults(totalHeader)
			expected := *resumeTotal
			resumeTotal = nil
			if totalErr != nil || !present || total != expected || listingVersion <= 0 || respVersion <= 0 || respVersion != listingVersion {
				scope := syncCursorScope(c.Plane(), full, effectiveSince, libraryVersion, listingVersion, pageTotals{total: expected, known: true}, stableOrder)
				if restartErr := db.RestartSyncCursorContext(ctx, resource, scope); restartErr != nil {
					return failPass(fmt.Errorf("discarding unverified resume cursor for %s: %w", resource, restartErr))
				}
				if itemResource && respVersion > 0 && respVersion < listingVersion {
					// A restored library: rows of the discarded prefix can
					// carry versions above the ones it lists now.
					if err := db.ClearResourceVersionsContext(ctx, storeResource); err != nil {
						return failPass(fmt.Errorf("clearing versions of the discarded %s prefix: %w", resource, err))
					}
					if err := recordItemLibraryRestored(ctx, db, c.Plane(), listingVersion); err != nil {
						return failPass(err)
					}
				}
				if respVersion > 0 {
					// The old watermark must not outlive a restored library.
					libraryVersion = min(libraryVersion, respVersion)
				}
				cursor = ""
				resumed = false
				listingVersion = 0
				listingVersionFixed = false
				// Keep effectiveSince and the original watermark. No rows
				// from this unverified suffix have reached the mirror.
				continue
			}
		}
		if !listingVersionFixed {
			listingVersion = respVersion
			listingVersionFixed = true
		} else if respVersion <= 0 || respVersion != listingVersion {
			listingVersionStable = false
		}

		// Every synced endpoint answers a bare array. A proxy can answer an
		// object with status 200.
		items, extractErr := decodeListPage[json.RawMessage](data, resource+" page")
		if extractErr != nil {
			return syncResult{Resource: resource, Count: totalCount, Err: extractErr, Duration: time.Since(started)}
		}
		// Check the page against Total-Results before it is stored or the pass
		// can end on it. A contradiction means the response is not the
		// listing it claims to be: refuse the pass without sweeping or
		// checkpointing instead of reading a partial array as complete.
		pageStart, _ := strconv.Atoi(params[pageSize.cursorParam])
		if tagListing {
			if canReadTagHeaders && pagesObserved == 0 && zeroTagTotal(totalHeader) &&
				(len(items) > 0 || !isLocalZoteroAPI(c.Plane())) {
				first := tagSyncPage{data, respVersion, totalHeader}
				if pageStart != 0 || effectiveSince > 0 {
					first, err = fetchTagSyncPage(ctx, tagHeaderClient, path, 0, pageSize.limit)
					if err != nil {
						return failTagSnapshot(ctx, db, err, started)
					}
				}
				return syncTagSnapshot(ctx, tagHeaderClient, db, c.Plane(), path, first, pageSize.limit, maxPages, headRefresh, started)
			}
			if err := validateTagRows(items, pageStart, nil); err != nil {
				return failPass(fmt.Errorf("fetching %s: %w", resource, err))
			}
			if clearVersions {
				if err := db.ClearResourceVersionsContext(ctx, storeResource); err != nil {
					return failPass(fmt.Errorf("clearing stale-plane versions for %s: %w", resource, err))
				}
				clearVersions = false
			}
		}
		pagesObserved++
		if terr := totals.observe(totalHeader, pageStart, len(items)); terr != nil {
			return failPass(fmt.Errorf("fetching %s: %w", resource, terr))
		}
		checkRegression := !full && sinceVersion == 0 && storedVersion > 0 && pagesFetched == 0
		pageVersion := respVersion
		if pageVersion == 0 && ((!versionFixed && libraryVersion == 0) || checkRegression) {
			// The desktop reports no usable version for a library that never synced.
			pageVersion = pageMaxObjectVersion(data)
		}
		comparisonVersion := pageVersion
		versionKnown := pageVersion > 0
		if checkRegression && (readAll && respVersion <= 0 ||
			!versionKnown && len(items) == 0 && totals.verified() && totals.total == 0) {
			// An empty desktop response has no version to compare with since,
			// and the first page of a whole listing need not hold the newest.
			// Its unfiltered versions snapshot distinguishes a quiet library
			// from a restored library whose changes all fall below our cursor.
			var versionErr error
			comparisonVersion, versionErr = syncCurrentResourceVersion(ctx, requestClient, path)
			if versionErr != nil {
				return failPass(fmt.Errorf("checking %s library version: %w", resource, versionErr))
			}
			versionKnown = true
		}
		if checkRegression && versionKnown && comparisonVersion < storedVersion {
			reportLibraryRestored(ctx, resource)
			// A restored desktop can reuse the same URL with lower versions.
			// Full sync also clears row versions, so old rows cannot reject
			// the restored plane's authoritative values.
			// Only reset this feed here: the sibling may have published rows
			// since the shared preflight.
			if itemResource {
				if err := db.ClearResourceVersionsContext(ctx, storeResource); err != nil {
					return failPass(fmt.Errorf("clearing regressed versions for %s: %w", resource, err))
				}
				if err := recordItemLibraryRestored(ctx, db, c.Plane(), storedVersion); err != nil {
					return failPass(err)
				}
			}
			if !headRefresh && ctx.Value(syncDefaultPageCapContextKey{}) != nil {
				// A full pass cannot resume, so the default cap would stop
				// every run of a large library at the same page.
				maxPages = 0
			}
			return runSyncResourcePass(ctx, c, db, resource, 0, true, maxPages, inlineProgress, headRefresh)
		}
		if !versionFixed && libraryVersion == 0 && pageVersion > 0 {
			libraryVersion = pageVersion
		}

		// Only a walk from zero can compare every key with the total.
		// After a resume keep the terminal probe: a server that ignores
		// start can repeat the prefix up to and past the advertised end.
		nextCursor := ""
		if !isSchemaSyncResource(resource) && len(items) == pageSize.limit && (resumed || !totals.verified() || pageStart+len(items) < totals.total) {
			nextCursor = strconv.Itoa(pageStart + len(items))
		}

		if len(items) == 0 {
			if terr := totals.finish(pageStart); terr != nil {
				return failPass(fmt.Errorf("fetching %s: %w", resource, terr))
			}
			completedNaturally = true
			break
		}

		// The store skips rows it cannot key. Such a page cannot justify
		// either a sweep or a checkpoint past the unread object.
		if !tagListing || full {
			priorKeys := len(seenKeys)
			var missing, firstMissing int
			for i, entry := range items {
				if key := pendingWriteID(storeResource, entry); key != "" {
					seenKeys[key] = true
				} else if !tagListing { // validateTagRows checks tag names separately.
					if missing == 0 {
						firstMissing = pageStart + i
					}
					missing++
				}
			}
			if missing > 0 {
				reportPageAnomaly(len(items), 0, missing)
				return failPass(degradedErr(fmt.Errorf("%s: no object identity at offset %d", resource, firstMissing)))
			}
			if !tagListing && nextCursor != "" && !totals.known && len(seenKeys) == priorKeys {
				return failPass(degradedErr(fmt.Errorf("%s: pagination returned no new keys at offset %d", resource, pageStart)))
			}
		}
		toStore := items
		if tagListing {
			// The desktop sends every tag on every pass: write what changed.
			if toStore, err = unmirroredRows(ctx, db, storeResource, items); err != nil {
				return failPass(err)
			}
		}
		stored, extractFailures, err := upsertResourceBatch(ctx, db, resource, toStore)
		if err != nil {
			return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("upserting batch for %s: %w", resource, err), Duration: time.Since(started)}
		}
		consumedTotal += len(toStore)
		extractFailureTotal += extractFailures
		if len(toStore) > 0 && (stored == 0 || extractFailures > 0) {
			reportPageAnomaly(len(items), stored, extractFailures)
		}

		totalCount += stored
		atomic.AddInt64(&progressCount, int64(stored))

		// Progress reporting (include rate limit info when active)
		currentRate := c.RateLimit()
		if humanFriendly {
			// \r in-place progress only works for a
			// single writer. With concurrency>1 the workers' interleaved \r
			// updates garble the terminal, so suppress per-page progress then and
			// rely on the per-resource "N synced (done)" summary; single-worker
			// runs keep the live in-place counter.
			if inlineProgress {
				if currentRate > 0 {
					fmt.Fprintf(os.Stderr, "\r  %s: %d synced [%.1f req/s]", resource, atomic.LoadInt64(&progressCount), currentRate)
				} else {
					fmt.Fprintf(os.Stderr, "\r  %s: %d synced", resource, atomic.LoadInt64(&progressCount))
				}
			}
		} else {
			if currentRate > 0 {
				emitSyncEvent(ctx, struct {
					Event    string  `json:"event"`
					Resource string  `json:"resource"`
					Fetched  int64   `json:"fetched"`
					RateRPS  float64 `json:"rate_rps"`
				}{
					Event:    "sync_progress",
					Resource: resource,
					Fetched:  atomic.LoadInt64(&progressCount),
					RateRPS:  currentRate,
				})
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Fetched  int64  `json:"fetched"`
				}{
					Event:    "sync_progress",
					Resource: resource,
					Fetched:  atomic.LoadInt64(&progressCount),
				})
			}
		}

		// Keep the pass explicitly unfinished until its terminal checks and
		// sweep succeed. Full passes keep the initial zero cursor rather than
		// a suffix offset because their sweep also needs every prior key.
		if !full {
			resumeCursor := nextCursor
			if resumeCursor == "" {
				resumeCursor = "0"
			}
			if err := db.SaveSyncResumeStateContext(ctx, resource, resumeCursor, syncCursorScope(c.Plane(), full, effectiveSince, libraryVersion, listingVersion, totals, stableOrder), stateCount()); err != nil {
				return failPass(degradedErr(fmt.Errorf("saving the resume cursor for %s: %w", resource, err)))
			}
		}

		pagesFetched++

		if nextCursor == "" {
			// A short page ends the listing only if the server's count
			// agrees; otherwise the response was partial and the sweep and
			// the version checkpoint below must not treat it as complete.
			if terr := totals.finish(pageStart + len(items)); terr != nil {
				return failPass(fmt.Errorf("fetching %s: %w", resource, terr))
			}
			completedNaturally = true
			break
		}

		// Enforce page ceiling to prevent runaway syncs on large-catalog APIs
		if maxPages > 0 && pagesFetched >= maxPages {
			if humanFriendly {
				fmt.Fprintf(os.Stderr, "\n  %s: reached --max-pages limit (%d pages, %d items)\n", resource, maxPages, totalCount)
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{
					Event:    "sync_warning",
					Resource: resource,
					Reason:   "max_pages_cap_hit",
					Message:  fmt.Sprintf("reached --max-pages cap of %d; data may be truncated. Re-run with --max-pages 0 (unlimited) or higher to verify.", maxPages),
				})
			}
			incompleteReason = fmt.Sprintf("reached --max-pages cap of %d", maxPages)
			break
		}

		cursor = nextCursor
	}

	// Checkpoints converge only after a completed pass fully lands. The sweep
	// and the version/plane stamps below move together: the stamps are what let
	// the next incremental pass skip this data, so persisting them around a
	// failed sweep leaves stale rows and unconfirmed markers behind a cursor
	// that never revisits them (finding zotio-a7e373e8cbd6a1aa). Incremental
	// defensive exits keep their scoped resume cursor instead; full defensive
	// exits keep a zero cursor because they also lack the earlier seen-key set.
	var deferredCheckpoint *syncDeferredCheckpoint
	// unrecovered is set when the listing moved and its unseen objects could
	// not be read; the checkpoint then stays.
	var unrecovered error
	if completedNaturally {
		// A resumed pass knows only the keys of this process, so it also
		// refetches the prefix an earlier process stored.
		//
		// The library version of Zotero 7 and 9 ignores local edits, so on the
		// desktop a stable one does not prove that a paged walk read one
		// snapshot. A resumed pass has no such check: refetching its prefix
		// would keep a capped first sync from ever finishing.
		unprovenPages := pagesObserved > 1 && !resumed && isLocalZoteroAPI(c.Plane())
		// Duplicate keys can mask an omitted object even with a stable
		// header. A resumed pass does not have the prefix's key set.
		missingKeys := !resumed && totals.verified() && len(seenKeys) != totals.total
		moved := (!listingVersionStable || unprovenPages || missingKeys) && keyParam != ""
		if moved && !totals.known && listingVersion <= 0 {
			// This plane reports neither Total-Results nor a version, so no
			// walk can be verified and holding the checkpoint would hold it
			// for good.
			moved = false
			message := "the API reports neither Total-Results nor a library version, so objects that moved between pages cannot be detected; rerun `" + syncCommandFor("zotio sync --full") + "` if objects are missing"
			if humanFriendly {
				fmt.Fprintf(os.Stderr, "warning: %s: %s\n", resource, message)
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{"sync_anomaly", resource, "listing_unverifiable", message})
			}
		}
		var listed map[string]bool
		if moved {
			listed, unrecovered = readListedKeys(ctx, requestClient, path, effectiveSince)
			if unrecovered == nil {
				unseen := unseenKeys(listed, seenKeys)
				keyedReads := (len(unseen) + keyedReadBatchSize - 1) / keyedReadBatchSize
				if resumed && keyedReads > (len(listed)+pageSize.limit-1)/pageSize.limit {
					// The next run walks from the start, which costs less.
					unrecovered = fmt.Errorf("a resumed pass has %d unread objects, more than a new walk costs", len(unseen))
				} else {
					var stored int
					stored, unrecovered = storeUnseenKeys(ctx, requestClient, db, resource, path, unseen)
					totalCount += stored
				}
			}
			if err := ctx.Err(); err != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: err, Duration: time.Since(started)}
			}
		}
		// Reap rows absent from this listing. Only the union of both
		// listings can confirm a permanent item deletion.
		// The whole rule, in one predicate, because it is one rule: absence is
		// evidence of deletion only when presence was possible. The pass must
		// be complete, unfiltered, count-verified, and read from one snapshot.
		//
		//   completedNaturally  — pagination reached the end. Truncation is not
		//     a request param, so the param check below cannot see it:
		//     `--full --max-pages 1` over a multi-page resource issues perfectly
		//     unfiltered requests and still observes only a prefix. This is
		//     also enforced by the enclosing block, and restated here anyway so
		//     the pair reads as a rule rather than as two accidents 35 lines
		//     apart — a reviewer already misread the nesting once.
		//   observedEveryObject — no request narrowed WHICH objects could come
		//     back. Gated on this and NOT on `full`, because `full` is the
		//     user's intent while this is the property: `--full --since N`
		//     keeps full true while every request carries a since filter, so
		//     the plane omits unchanged objects. The sweep then read those
		//     absences as deletions, reaped almost the whole mirror, and (once
		//     markers existed) retired every deletion marker as confirmed,
		//     reopening the resurrection window through a documented flag
		//     combination. Do not reintroduce a flag-shaped gate here.
		//
		// Deliberately NOT gated on len(seenKeys) > 0: a genuinely empty
		// resource (e.g. an empty trash) completes naturally with zero keys, and
		// that is a real answer, not a failed fetch — any request or decode
		// error returns early above, well before completedNaturally can become
		// true, so nothing here can misread "fetch failed" as "resource is
		// empty". Requiring a non-empty seenKeys left a phantom items-trash row
		// unreapable forever, because the live trash was legitimately empty on
		// every pass.
		observedEverything := completedNaturally && observedEveryObject
		// Global schema endpoints return one unpaginated response and are exempt.
		countsVerified := isSchemaSyncResource(resource) || totals.verified()
		shouldSweep := full || resource == "schema"
		orderVerified := stableOrderSupported && (stableOrder || pagesObserved <= 1 || isSchemaSyncResource(resource))
		// A stable order prevents edits from moving keys, but a delete plus
		// an insert can shift offsets without changing Total-Results. Require
		// an unchanged library version across pages, not object versions.
		snapshotVerified := !moved && (pagesObserved == 1 || (listingVersion > 0 && listingVersionStable)) &&
			// Two stored spellings of a tag can answer as one name. One whole
			// response whose count matches needs no distinct keys.
			(isSchemaSyncResource(resource) || len(seenKeys) == totals.total || (tagListing && pagesObserved == 1))
		sweepVerified := countsVerified && orderVerified && snapshotVerified
		var keyListingErr error
		if full && observedEverything && keyParam != "" && (resource != "collections" || pagesObserved > 1) && storeResource == resource && !sweepVerified {
			// An erased collection whose members still name it stays until they
			// are repaired (holdCollectionsWithMembers, below).
			//
			// A single key response needs no offset or version proof. Use
			// its keys instead of the walk's, not their union: a key listed
			// on an earlier page can be gone by the time the key read runs.
			if !moved {
				listed, keyListingErr = readListedKeys(ctx, requestClient, path, effectiveSince)
				if err := ctx.Err(); err != nil {
					return syncResult{Resource: resource, Count: totalCount, Err: err, Duration: time.Since(started)}
				}
			} else if listed == nil {
				keyListingErr = unrecovered
			}
			if listed != nil {
				seenKeys, sweepVerified = listed, true
			}
		}
		// A keyed recovery may have discovered another library. Its key
		// listing is not evidence that rows of this mirror disappeared.
		if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
			return syncResult{Resource: resource, Count: totalCount, Err: err, Duration: time.Since(started)}
		}
		readyToSweep := shouldSweep && observedEverything && sweepVerified
		if readyToSweep && resource == "collections" {
			if err := holdCollectionsWithMembers(ctx, db, seenKeys); err != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("reading the members of deleted collections: %w", err), Duration: time.Since(started)}
			}
		}
		if readyToSweep && storeResource == resource {
			// A top-level alias fetches a strict subset, so only the canonical
			// resource can sweep. A sweep failure must not advance its checkpoint.
			sweep := db.SweepMissingContext
			if itemResource {
				// The sibling pass may not have stored a move to or from the
				// trash yet. A --full run removes erased text once both have
				// (reapErasedFulltext).
				sweep = db.SweepMissingKeepingTextContext
				if syncObservesBothItemStates(ctx) {
					sweep = db.SweepMovedItemsContext
				}
			}
			reaped, rerr := sweep(ctx, storeResource, seenKeys)
			if rerr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("reaping deleted %s rows: %w", storeResource, rerr), Duration: time.Since(started)}
			}
			syncChangeTrackerFrom(ctx).addDeleted(storeResource, reaped)
			recordSyncReaped(ctx, storeResource, "full_pass", reaped)
			if storeResource == "items" || storeResource == "items-trash" {
				recordSyncFullObservation(ctx, storeResource, seenKeys)
			}
			if reaped > 0 && humanFriendly {
				fmt.Fprintf(os.Stderr, "  reaped %d %s row(s) for objects that no longer exist\n", reaped, storeResource)
			}
		} else if full && !observedEverything && storeResource == resource {
			// The user asked for --full and is not getting the sweep. Say so:
			// silence here is what let a filtered pass masquerade as a complete
			// one. Everything else --full means (cursor reset, stored-version
			// invalidation, authoritative re-fetch) still happened.
			//
			// Same two channels every other sync warning uses — stderr prose
			// when human-friendly, a sync_anomaly event otherwise — rather than
			// a third path that an --agent run would never see.
			if humanFriendly {
				fmt.Fprintf(os.Stderr,
					"warning: skipped reaping deleted %s rows because this pass was filtered (--since-version narrows the response, so absent objects are unchanged, not deleted); run `%s` without --since-version to reap\n",
					canonicalStoreResource(resource), syncCommandFor("zotio sync --full"))
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{
					Event:    "sync_anomaly",
					Resource: canonicalStoreResource(resource),
					Reason:   "sweep_skipped_filtered_pass",
					Message:  "--full combined with a narrowing filter (--since-version): absent objects are unchanged, not deleted, so no rows were reaped and no deletion markers were confirmed",
				})
			}
		} else if full && !countsVerified && storeResource == resource {
			// Unfiltered and complete by the page walk, but the API did not
			// report Total-Results on every page, so completeness cannot be
			// confirmed. Skip the sweep and say so, like the filtered case.
			if humanFriendly {
				fmt.Fprintf(os.Stderr,
					"warning: skipped reaping deleted %s rows because the API did not report Total-Results on every page, so the listing cannot be confirmed complete; rerun `%s` against an API that does\n",
					canonicalStoreResource(resource), syncCommandFor("zotio sync --full"))
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{
					Event:    "sync_anomaly",
					Resource: canonicalStoreResource(resource),
					Reason:   "sweep_skipped_unverified_total",
					Message:  "the API did not report Total-Results on every page, so the listing cannot be confirmed complete: no rows were reaped and no deletion markers were confirmed",
				})
			}
		} else if full && !orderVerified && storeResource == resource {
			remedy := "use an API with sort=dateAdded support or a complete one-page listing"
			if resource == "collections" {
				// The incremental reconciliation repairs the members first.
				remedy = "run `" + syncCommandFor("zotio sync") + "` to remove erased ones"
			}
			if humanFriendly {
				fmt.Fprintf(os.Stderr, "warning: skipped reaping deleted %s rows because this API listing has no edit-stable order; %s\n", resource, remedy)
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{
					Event:    "sync_anomaly",
					Resource: resource,
					Reason:   "sweep_skipped_unstable_order",
					Message:  "the API listing has no edit-stable order: no rows were reaped and no deletion markers were confirmed; " + remedy,
				})
			}
		} else if full && !snapshotVerified && storeResource == resource {
			message := "could not verify one complete key listing: no rows were reaped and no deletion markers were confirmed"
			if keyListingErr != nil {
				message += fmt.Sprintf(" (%v)", keyListingErr)
			}
			if humanFriendly {
				fmt.Fprintf(os.Stderr, "warning: skipped reaping deleted %s rows: %s; rerun `%s` against an API that reports a stable library version across pages\n", resource, message, syncCommandFor("zotio sync --full"))
			} else {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{"sync_anomaly", resource, "sweep_skipped_unverified_snapshot", message})
			}
		}
		if sinceVersion > 0 {
			// A threshold above the checkpoint leaves the versions between
			// them unread, so the checkpoint must not move past them.
			checkpoint, cerr := db.GetLibraryVersion(resource, c.Plane())
			if cerr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("reading library-version checkpoint for %s: %w", resource, cerr), Duration: time.Since(started)}
			}
			if sinceVersion > checkpoint {
				libraryVersion = checkpoint
			}
		}
		if unrecovered != nil {
			// Start over next time: a saved offset would skip the same object.
			if serr := db.RestartSyncCursorContext(ctx, resource, ""); serr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("restarting sync cursor for %s: %w", resource, serr), Duration: time.Since(started)}
			}
			moved := "the listing moved during the walk"
			if listingVersionStable {
				moved = "nothing proved that the pages of the listing belong together"
			}
			incompleteReason = fmt.Sprintf("%s and its unread objects were not fetched (%v); kept the previous checkpoint", moved, unrecovered)
			if headRefresh {
				// The one-page limit is intentional; an unread object within
				// that page is not.
				return syncResult{Resource: resource, Count: totalCount, Err: degradedErr(fmt.Errorf("%s: %w", moved, unrecovered)), Duration: time.Since(started)}
			}
			if !humanFriendly {
				emitSyncEvent(ctx, struct {
					Event    string `json:"event"`
					Resource string `json:"resource"`
					Reason   string `json:"reason"`
					Message  string `json:"message"`
				}{"sync_warning", resource, "moved_listing_unread", incompleteReason})
			}
		} else if syncDefersCheckpoint(ctx, resource, full, storedVersion) {
			// The window this pass covered also owes its upstream deletions.
			// Its stamp commits with them in the run's deletion step, and a
			// feed that cannot be read keeps the checkpoint where it was.
			deferredCheckpoint = &syncDeferredCheckpoint{Since: storedVersion, Version: libraryVersion, Count: totalCount}
		} else {
			// Clear the resume cursor before advancing the version. If the version
			// write then fails, the next run can safely repeat this pass; advancing
			// it first could leave a stale cursor that skips rows on resume.
			if serr := db.SaveSyncResumeStateContext(ctx, resource, "", "", stateCount()); serr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("persisting sync checkpoint: %w", serr), Duration: time.Since(started)}
			}
			// Stamps converge with the pass they cover: the library-version
			// checkpoint is what lets the next incremental pass skip this data, so
			// it commits only once the sweep above has landed. Unconditional even
			// when no page carried a usable Last-Modified-Version (the local API
			// omits it for /items). Gating this on libraryVersion > 0 left
			// cursor_source NULL forever for exactly that resource, so PlaneChanged
			// stayed true and every sync re-wiped the stored row versions instead
			// of doing it once — permanently voiding the version-monotonic guard
			// and rewriting the whole table each run. library_version legitimately
			// stays 0 here; only the plane converges.
			saveVersion := db.SaveLibraryVersionContext
			if full && observedEverything {
				// A completed authoritative pass can repair a checkpoint from a
				// restored library, even when the plane URL did not change.
				saveVersion = db.ResetLibraryVersionContext
			}
			if serr := saveVersion(ctx, resource, c.Plane(), libraryVersion); serr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("persisting library-version checkpoint: %w", serr), Duration: time.Since(started)}
			}
		}
		if (reload || full) && itemLifecycleSibling(resource) != "" && sinceVersion == 0 && unrecovered == nil {
			if _, err := db.ExecWrite(ctx, `DELETE FROM sync_state WHERE resource_type = ? AND cursor_source = ?`, "reload:"+resource, c.Plane()); err != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("clearing item version reload: %w", err), Duration: time.Since(started)}
			}
		}
		if resource == "schema" && zoteroSchemaVersion != "" && observedEverything {
			if serr := db.SaveZoteroSchemaVersionContext(ctx, resource, zoteroSchemaVersion); serr != nil {
				return syncResult{Resource: resource, Count: totalCount, Err: fmt.Errorf("persisting Zotero schema version: %w", serr), Duration: time.Since(started)}
			}
		}
	}
	if full && !completedNaturally {
		return syncResult{
			Resource: resource,
			Count:    totalCount,
			Err:      fmt.Errorf("full sync incomplete: %s; restart with --full --max-pages 0", incompleteReason),
			Duration: time.Since(started),
		}
	}

	// A newer mirrored version or a pending deletion can also keep every
	// row out of the store after successful key extraction.
	if !humanFriendly && consumedTotal > extractFailureTotal && totalCount == 0 {
		emitSyncEvent(ctx, map[string]any{
			"event": "sync_anomaly", "resource": resource, "reason": "stored_count_zero_after_extraction",
			"consumed": consumedTotal, "stored": 0, "extract_failures": extractFailureTotal,
		})
	}

	if deferredCheckpoint != nil {
		// sync_complete waits for the deletion transaction that commits
		// this pass's checkpoint (applyUpstreamDeletions).
		deferredCheckpoint.Duration = time.Since(started)
	} else if completedNaturally && unrecovered == nil {
		emitSyncComplete(ctx, resource, totalCount, time.Since(started))
	}

	result := syncResult{Resource: resource, Count: totalCount, Duration: time.Since(started), Deferred: deferredCheckpoint}
	if !completedNaturally || unrecovered != nil {
		// A pass stopped early is incremental (a full one returned above): its
		// cursor is saved, but the mirror holds a prefix of the resource.
		result.Incomplete = incompleteReason
		if result.Incomplete == "" {
			result.Incomplete = "pagination stopped before the end of the resource"
		}
	}
	return result
}

// paginationDefaults holds the resolved pagination parameter names and page size.
type paginationDefaults struct {
	cursorParam string
	limitParam  string
	limit       int
}

// determinePaginationDefaults returns the pagination parameter names to use.
func determinePaginationDefaults() paginationDefaults {
	return paginationDefaults{
		cursorParam: "start",
		limitParam:  "limit",
		limit:       100,
	}
}

// determineSinceParam returns the query parameter name for incremental sync filtering.
func determineSinceParam() string {
	return "since"
}

// syncCurrentResourceVersion reads the complete, unfiltered versions snapshot
// when a quiet desktop response carries no version. The maximum is enough to
// detect a cursor above every current object; it never advances that cursor.
func syncCurrentResourceVersion(ctx context.Context, c syncHTTPClient, path string) (int, error) {
	headerClient, ok := c.(syncVersionHeaderHTTPClient)
	if !ok {
		return 0, fmt.Errorf("version snapshot requires Total-Results support")
	}
	data, version, totalHeader, err := headerClient.GetWithVersionAndHeaderContext(ctx, path, map[string]string{"format": "versions"}, "Total-Results")
	if err != nil {
		return 0, err
	}
	if version > 0 {
		return version, nil
	}
	var versions map[string]int
	if err := json.Unmarshal(data, &versions); err != nil {
		return 0, fmt.Errorf("decoding version snapshot: %w", err)
	}
	if versions == nil {
		return 0, fmt.Errorf("version snapshot is null")
	}
	var totals pageTotals
	if err := totals.observe(totalHeader, 0, len(versions)); err != nil {
		return 0, err
	}
	if !totals.verified() {
		return 0, fmt.Errorf("version snapshot has no Total-Results")
	}
	if err := totals.finish(len(versions)); err != nil {
		return 0, err
	}
	for _, objectVersion := range versions {
		if objectVersion < 0 {
			return 0, fmt.Errorf("version snapshot contains a negative version")
		}
		version = max(version, objectVersion)
	}
	return version, nil
}

// pageMaxObjectVersion returns the highest Zotero object version in a list
// response body. A malformed or non-array body returns zero so a missing
// version degrades to the current no-cursor behavior.
func pageMaxObjectVersion(data json.RawMessage) int {
	var objects []map[string]any
	if err := json.Unmarshal(data, &objects); err != nil {
		return 0
	}

	maxVersion := 0
	for _, object := range objects {
		version, ok := object["version"].(float64)
		if !ok {
			nested, nestedOK := object["data"].(map[string]any)
			if !nestedOK {
				continue
			}
			version, ok = nested["version"].(float64)
		}
		if ok && int(version) > maxVersion {
			maxVersion = int(version)
		}
	}
	return maxVersion
}

func upsertResourceBatch(ctx context.Context, db *store.Store, resource string, items []json.RawMessage) (int, int, error) {
	if err := syncLibraryGuardFrom(ctx).check(items); err != nil {
		return 0, 0, err
	}
	storeResource := canonicalStoreResource(resource)
	// Rows pulled from the read plane predate any write the read plane has not
	// caught up with yet; merge those writes back in before they are stored.
	// A marker lookup failure is fatal to the page (finding
	// zotio-331e9da9181eaed3): storing the raw page without suppression would
	// resurrect a purged item the later passes never remove.
	//
	// A listed key confirms the create part of its marker first, so the
	// reconciliation replays only the updates the listed row may still lack.
	if err := confirmListedCreates(ctx, db, storeResource, items); err != nil {
		return 0, 0, err
	}
	reconciled, _, rerr := reconcilePendingWrites(ctx, db, storeResource, items)
	if rerr != nil {
		return 0, 0, rerr
	}
	items = reconciled
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	var stored, extractFailures int
	err := trackSyncRowChanges(ctx, db, func() []syncRowRef {
		return syncBatchRowRefs(resource, items)
	}, func(ctx context.Context) error {
		var werr error
		stored, extractFailures, werr = writeResourceBatch(ctx, db, resource, items)
		return werr
	})
	if err != nil {
		return stored, extractFailures, err
	}
	return stored, extractFailures, confirmLifecycleSiblingWrites(ctx, db, storeResource, items)
}

// itemLifecycleSibling names the other item state of an item resource, or ""
// for any other resource.
func itemLifecycleSibling(storeResource string) string {
	switch storeResource {
	case "items":
		return "items-trash"
	case "items-trash":
		return "items"
	}
	return ""
}

// withoutCreateEntries removes the create entries (field "item") from a
// marker's change list. hadCreate reports whether there were any; rest is the
// remaining list, nil when nothing remains.
func withoutCreateEntries(changes []byte) (rest []byte, hadCreate bool, err error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(changes, &entries); err != nil {
		return nil, false, err
	}
	kept := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		var head struct {
			Field string `json:"field"`
		}
		if json.Unmarshal(entry, &head) == nil && head.Field == "item" {
			hadCreate = true
			continue
		}
		kept = append(kept, entry)
	}
	if !hadCreate || len(kept) == 0 {
		return nil, hadCreate, nil
	}
	rest, err = json.Marshal(kept)
	return rest, hadCreate, err
}

// confirmListedCreates confirms the create part of every pending marker whose
// key the page lists, under the page's item resource or its lifecycle
// sibling: the read plane has the object, under either state. Only the create
// entries go; update entries recorded after the create stay for the replay
// rule, so a listed copy that lacks an update keeps it pending. A marker that
// was only a create clears. Deletion markers are untouched (ADR-0007).
func confirmListedCreates(ctx context.Context, db *store.Store, storeResource string, items []json.RawMessage) error {
	sibling := itemLifecycleSibling(storeResource)
	if sibling == "" {
		return nil
	}
	listed := make(map[string]bool, len(items))
	for _, raw := range items {
		if id := pendingWriteID(storeResource, raw); id != "" {
			listed[id] = true
		}
	}
	for _, resourceType := range []string{storeResource, sibling} {
		pending, err := db.PendingWritesContext(ctx, resourceType)
		if err != nil {
			return fmt.Errorf("reading pending writes for %s: %w", resourceType, err)
		}
		for id, mark := range pending {
			if !listed[id] || mark.Deleted {
				continue
			}
			rest, hadCreate, err := withoutCreateEntries(mark.Changes)
			if err != nil || !hadCreate {
				continue // unreadable markers keep the reconciliation's rule
			}
			if rest == nil {
				err = db.ClearPendingWrite(ctx, resourceType, id)
			} else {
				err = db.ReplacePendingWriteChanges(ctx, resourceType, id, rest)
			}
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "warning: could not confirm the create of %s: %v\n", id, err)
			}
		}
	}
	return nil
}

// confirmLifecycleSiblingWrites confirms pending updates recorded under the
// other item state. An item lives under items or items-trash, and a write
// recorded under items (every create and update is) is confirmed when the
// read plane shows the object under either: an item zotio created and then
// moved to the trash is listed only by /items/trash, so the items
// reconciliation never saw it and its marker outlived the write until the
// TTL. Create entries were already confirmed (confirmListedCreates); the
// rest clears when its changes are already on the listed row or cannot be
// replayed onto it, the rule reconcilePendingWrites applies. Deletion markers
// are untouched (ADR-0007).
func confirmLifecycleSiblingWrites(ctx context.Context, db *store.Store, storeResource string, items []json.RawMessage) error {
	sibling := itemLifecycleSibling(storeResource)
	if sibling == "" {
		return nil
	}
	pending, err := db.PendingWritesContext(ctx, sibling)
	if err != nil {
		return fmt.Errorf("reading pending writes for %s: %w", sibling, err)
	}
	if len(pending) == 0 {
		return nil
	}
	for _, raw := range items {
		id := pendingWriteID(storeResource, raw)
		mark, ok := pending[id]
		if id == "" || !ok || mark.Deleted {
			continue
		}
		if _, changed, replayable := replayPendingChanges(raw, mark.Changes); replayable && changed {
			continue // the listed row still lacks the write
		}
		if err := db.ClearPendingWrite(ctx, sibling, id); err != nil {
			if ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "warning: could not clear pending write for %s: %v\n", id, err)
		}
	}
	return nil
}

// syncBatchRowRefs names the mirror rows a page write targets, keyed exactly
// as writeResourceBatch keys them. Duplicates within a page name one row.
func syncBatchRowRefs(resource string, items []json.RawMessage) []syncRowRef {
	refs := make([]syncRowRef, 0, len(items))
	seen := make(map[syncRowRef]bool, len(items))
	for _, item := range items {
		var obj map[string]any
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		target := canonicalStoreResource(resource)
		ref := syncRowRef{resource: target, id: extractID(target, obj)}
		if ref.id == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}

// writeResourceBatch stores one reconciled page under the resource's store
// type.
func writeResourceBatch(ctx context.Context, db *store.Store, resource string, items []json.RawMessage) (int, int, error) {
	storeResource := canonicalStoreResource(resource)
	// store.UpsertBatch has its own generated ID map;
	// key resources with sync-local overrides here so tags and global schema
	// rows do not drop as primary_key_unresolved.
	if _, hasOverride := resourceIDFieldOverrides[storeResource]; hasOverride {
		return upsertResourceBatchWithExtractedIDs(ctx, db, storeResource, items)
	}
	return db.UpsertBatchContext(ctx, storeResource, items)
}

// sync-owned ID overrides are applied before keyed batch
// writes so generated store metadata drift cannot drop name-keyed Zotero rows.
func upsertResourceBatchWithExtractedIDs(ctx context.Context, db *store.Store, resource string, items []json.RawMessage) (int, int, error) {
	ids := make([]string, 0, len(items))
	payloads := make([]json.RawMessage, 0, len(items))
	var extractFailures int
	for _, item := range items {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			continue
		}
		id := extractID(resource, obj)
		if id == "" {
			extractFailures++
			continue
		}
		ids = append(ids, id)
		payloads = append(payloads, item)
	}
	stored, err := db.UpsertKeyedContext(ctx, resource, ids, payloads)
	if err != nil {
		return 0, extractFailures, err
	}
	// stored, not len(ids): a row the plane re-sent at an older version is
	// retained as newer and writes nothing.
	return stored, extractFailures, nil
}

func canonicalStoreResource(resource string) string {
	// top-level list aliases
	// contain the same records as their parent resource; store them under the
	// canonical type so explicit alias syncs do not flip resource_type metadata.
	switch resource {
	case "items-top":
		return "items"
	case "collections-top":
		return "collections"
	default:
		return resource
	}
}

// isCriticalSyncResource reports whether a sync resource failure must fail the
// run on its own. Items and its trash feed are the library itself: a mirror
// that missed either one must not be reported as 'Sync complete'.
func isCriticalSyncResource(resource string) bool {
	return resource == "items" || resource == "items-trash"
}

// normalizeSyncResources preserves the caller's resource order while removing
// duplicate work. An items sync always includes the trash feed so the local
// store can discover item deletions; a trash-only sync remains independent.
func normalizeSyncResources(resources []string) []string {
	normalized := make([]string, 0, len(resources)+1)
	seen := make(map[string]struct{}, len(resources)+1)
	hasItems := false

	for _, resource := range resources {
		if _, exists := seen[resource]; exists {
			continue
		}
		seen[resource] = struct{}{}
		normalized = append(normalized, resource)
		hasItems = hasItems || resource == "items"
	}

	if hasItems {
		if _, hasTrash := seen["items-trash"]; !hasTrash {
			normalized = append(normalized, "items-trash")
		}
	}

	return normalized
}

func defaultSyncResources() []string {
	// default sync avoids
	// overlapping top-level aliases because /items and /collections already
	return []string{
		"collections",
		"items",
		"items-trash",
		"schema",
		"schema-creator-fields",
		"schema-item-fields",
		"searches",
		"tags",
	}
}

// syncResourcePath maps resource names to their actual API endpoint paths.
func syncResourcePath(resource string) (string, error) {
	if p, ok := syncResourcePaths[resource]; ok {
		return p, nil
	}
	return "", fmt.Errorf("unknown sync resource %q", resource)
}

var syncResourcePaths = map[string]string{
	"collections":           "/collections",
	"collections-top":       "/collections/top",
	"items":                 "/items",
	"items-top":             "/items/top",
	"items-trash":           "/items/trash",
	"schema":                "/itemTypes",
	"schema-creator-fields": "/creatorFields",
	"schema-item-fields":    "/itemFields",
	"searches":              "/searches",
	"tags":                  "/tags",
}

// validateSyncResources refuses, as a usage error naming the valid ones, any
// resource sync cannot dispatch: the per-item-type schema resources and the
// flat registry. sync and watch share it.
func validateSyncResources(resources []string) error {
	for _, resource := range resources {
		if _, dependent := dependentSchemaSyncResources[resource]; dependent {
			continue
		}
		if _, err := syncResourcePath(resource); err != nil {
			names := slices.AppendSeq(slices.Collect(maps.Keys(syncResourcePaths)), maps.Keys(dependentSchemaSyncResources))
			slices.Sort(names)
			return usageErr(fmt.Errorf("%w; valid names: %s", err, strings.Join(names, ", ")))
		}
	}
	return nil
}

// resourceIDFieldOverrides is the store's shared map: both sync and the
// store's UpsertBatch must key rows identically, so there is one definition.
var resourceIDFieldOverrides = store.ResourceIDFieldOverrides

// extractID delegates to the store's identity function so sync-owned keyed
// writes and direct UpsertBatch calls cannot disagree about composite tag IDs.
func extractID(resource string, obj map[string]any) string {
	return store.ExtractResourceID(resource, obj)
}
