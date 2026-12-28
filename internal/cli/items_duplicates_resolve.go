// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Duplicate resolution mutation command.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/mutation"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

const duplicateResolveStrategyKeepMostComplete = "keep-most-complete"

// Centralize the high-risk title matcher warning for CLI output and tests.
const duplicateResolveTitleWarning = "warning: --title matches by title and can group distinct items; review the preview carefully before applying"

const duplicateResolveMergeKind = "duplicate_merge"
const duplicateResolveMergePartialKind = "duplicate_merge_partial"

const duplicateResolveCapability = "items duplicates resolve"

const duplicateResolveOperation = "items.duplicates.resolve"
const duplicateResolveAttempts = 3

type duplicateResolveItem struct {
	Key             string
	Version         int
	Data            map[string]any
	Collections     []string
	Tags            []map[string]any
	Completeness    int
	HasDOI          bool
	HasPDF          bool
	ReadingCount    int
	Children        []duplicateResolveChild
	TrashedChildren map[string]struct{}
	Deleted         bool
}

func newItemsDuplicatesResolveCmd(flags *rootFlags) *cobra.Command {
	var strategy string
	var flagDOI bool
	var flagTitle bool

	cmd := &cobra.Command{
		Use:   "resolve",
		Short: "Merge duplicate items and move notes and attachments before trashing duplicates",
		Long: `Resolve duplicate items in the synced mirror.

By default, resolve matches only DOI groups with the same normalized title.
It ignores case and DOI wrappers such as doi: and doi.org.
A value that is not a DOI never makes a DOI group.
Use 'items duplicates' to see DOIs that resolve skips because titles differ.
The --title flag matches equal titles, not near matches. It can group distinct
items that share a title. Review the preview before applying.

The keep-most-complete strategy ranks items by field completeness first.
Ties favor more child notes and annotations, then a DOI, then a PDF, then
the lowest item key.

For each duplicate, the preview lists field fills, collection and tag additions,
relation changes, child moves, children left with the duplicate, and the trash
change. Apply checks the current items and children on the Web API again.

Resolve moves notes and attachments with annotations or notes to the kept item.
Annotations stay with their attachment. Resolve also moves attachments without a
matching copy on the kept item. Stored files match only by a non-empty MD5 hash.
Linked attachments match by their link details, or by path for linked files.
Matching attachments stay with the duplicate only if neither source shows notes
or annotations. Resolve moves the attachment when it cannot verify both sources.
Resolve never copies or deletes file bytes.

Resolve fills empty fields and creators only when both items have the same type.
When both items have a value, the kept item's value stays. The preview names the
duplicate's differing title, short title, abstract and Extra lines, shortened.
It does not name other differing fields.
It does not copy the duplicate's citation key. It adds collections and tags.
It records the duplicate's URI in dc:replaces and carries over older replacement
links. It drops related-item links within the merge group.
Resolve does not rewrite links from other items to a merged duplicate.
Apply requires a known Zotero library ID and an API key that can read its notes.

Apply moves children first, updates the kept item, and trashes the duplicate last.
Resolve checks the children again before trashing. A new child can stop the merge.
A conflict stops that merge. Review its result before retrying.
Every merge requires --allow-destructive. Use --yes to apply.
After each merge, resolve reads the changed items back from the Web API and
updates the local mirror. If it cannot, a warning tells you to run 'zotio sync'.`,
		Example: `  zotio items duplicates resolve
  zotio items duplicates resolve --doi
  zotio items duplicates resolve --title
  zotio items duplicates resolve --doi --title --yes --allow-destructive`,
		Annotations: map[string]string{
			"mcp:read-only": "false",
		},
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strategy != duplicateResolveStrategyKeepMostComplete {
				return usageErr(fmt.Errorf("invalid --strategy value %q: must be %s", strategy, duplicateResolveStrategyKeepMostComplete))
			}

			// Default unresolved flag state to DOI-only instead of DOI+title.
			includeDOI, includeTitle := duplicateResolveIncludes(cmd, flagDOI, flagTitle)
			if !includeDOI && !includeTitle {
				return usageErr(errors.New("no matcher selected: drop --doi=false or pass --title"))
			}
			if includeTitle {
				fmt.Fprintln(cmd.ErrOrStderr(), duplicateResolveTitleWarning)
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if rawDB == nil {
				// Merges are planned from the mirror, so a missing mirror is
				// not "no duplicates": it is a library nobody inspected.
				// Preflight refuses this through the registry's synced_store
				// precondition; this is the same refusal for a run that
				// reaches RunE without it.
				return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, duplicateResolveCapability,
					preconditionSyncedStore, "local store not found; duplicate resolution plans its merges from the synced mirror",
					preconditionRemediation(preconditionSyncedStore))
			}
			defer rawDB.Close()

			ready, _, err := importItemsMirrorReady(cmd.Context(), rawDB)
			if err != nil {
				return err
			}
			if !ready {
				return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, duplicateResolveCapability,
					preconditionSyncedStore, "duplicate resolution needs a completed items sync", preconditionRemediation(preconditionSyncedStore))
			}
			humanPreview := !flags.zoteroApply() && !flags.asJSON && !flags.quiet && isTerminal(cmd.OutOrStdout())
			var titles map[string]string
			if humanPreview {
				titles = make(map[string]string)
			}
			writer := duplicateResolveWriter{flags: flags}
			ops, err := buildDuplicateResolveOps(cmd.Context(), localQueryStore{Store: rawDB}, &writer, titles, includeDOI, includeTitle)
			if err != nil {
				return err
			}
			if flags.zoteroApply() && len(ops) > 0 && mutation.CheckGates(mutationOptions(flags), ops) == nil {
				if err := writer.prepare(cmd.Context()); err != nil {
					return err
				}
			}
			applyCtx := cmd.Context()
			if writer.client != nil {
				var stop context.CancelFunc
				applyCtx, stop = context.WithCancel(applyCtx)
				defer stop()
				writer.stop = stop
				writer.client.SetContext(applyCtx)
				if mutationOutcomeRecorder != nil {
					writer.runID = mutation.NewRunID(time.Now())
				}
			}
			env, runErr := runMutation(applyCtx, flags, duplicateResolveOperation, ops, func(opts *mutation.Options) {
				opts.RunID = writer.runID
			})
			runErr = duplicateResolveSurfacePartialWarnings(&env, runErr)
			if writer.barrier != nil {
				runErr = writer.barrier
			} else if env.Result != nil && env.Result.Summary.Applied == 0 && !resultHasCommittedWrite(env.Result) {
				var apiErr *client.APIError
				if errors.As(writer.firstFailure, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
					runErr = rateLimitErr(writer.firstFailure)
				}
			}
			env.Warnings = append(env.Warnings, writer.mirrorWarnings...)
			if env.Result != nil && env.Result.Summary.Applied > 0 && mirrorWriteThrough == nil {
				// Only the production entry points maintain the mirror.
				env.Warnings = append(env.Warnings, fmt.Sprintf(
					"the local mirror still shows the pre-merge state for %d merged duplicate(s); run 'zotio sync' after Zotero desktop syncs",
					env.Result.Summary.Applied,
				))
			}
			err = renderMutationResult(cmd, flags, env, runErr, itemsDuplicatesResolveSingleLine)
			if humanPreview {
				duplicateResolvePrintPreview(cmd.OutOrStdout(), env.Plan.Operations, titles)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&strategy, "strategy", duplicateResolveStrategyKeepMostComplete, "Resolution strategy (keep-most-complete)")
	cmd.Flags().BoolVar(&flagDOI, "doi", false, "Resolve duplicate DOI groups")
	// Flag help names title matching as an explicit riskier opt-in.
	cmd.Flags().BoolVar(&flagTitle, "title", false, "Opt into riskier duplicate title groups")

	return cmd
}

// Without an explicit --doi, DOI matching is on unless --title replaces it.
// Both results are false only when the caller turned every matcher off.
func duplicateResolveIncludes(cmd *cobra.Command, flagDOI, flagTitle bool) (bool, bool) {
	if !cmd.Flags().Changed("doi") {
		return !flagTitle, flagTitle
	}
	return flagDOI, flagTitle
}

type duplicateResolvePending struct {
	masterKey       string
	dupKey          string
	matcher         string
	mirrorChildren  []duplicateResolveChild
	groupKeys       map[string]struct{}
	expectedVersion int
	changes         []mutation.Change
}

func buildDuplicateResolveOps(ctx context.Context, db localQueryStore, writer *duplicateResolveWriter, titles map[string]string, includeDOI, includeTitle bool) ([]mutation.Op, error) {
	rows, err := duplicateResolveRows(ctx, db, includeDOI, includeTitle)
	if err != nil {
		return nil, fmt.Errorf("querying duplicates: %w", err)
	}
	readChildren := func(parent string, _ bool) ([]duplicateResolveChild, error) {
		return duplicateResolveLocalChildren(ctx, db, parent)
	}
	snapshots := map[string]duplicateResolveItem{}
	projected := map[string]duplicateResolveItem{}
	pending := make([]duplicateResolvePending, 0)
	plannedDupes := map[string]struct{}{}
	for _, row := range rows {
		matcher := sqlStringValue(row["group"])
		keys, err := duplicateResolveRowKeys(row)
		if err != nil {
			return nil, err
		}
		if len(keys) < 2 {
			continue
		}
		items, err := duplicateResolveItemsForKeys(db, keys, snapshots, readChildren)
		if err != nil {
			return nil, err
		}
		// A trashed copy takes no part in a merge, as target or as source: it
		// can outscore the live copy on completeness, and merging onto it then
		// trashes the only live record. What is left must still be a pair.
		live := make([]duplicateResolveItem, 0, len(items))
		for _, item := range items {
			if !item.Deleted {
				if prior, ok := projected[item.Key]; ok {
					item = prior
				}
				live = append(live, item)
			}
		}
		if len(live) < 2 {
			continue
		}
		master, ok := duplicateResolveMaster(live, plannedDupes)
		if !ok {
			continue
		}
		groupKeys := make(map[string]struct{}, len(live))
		for _, item := range live {
			groupKeys[item.Key] = struct{}{}
		}
		for _, item := range live {
			if item.Key == master.Key {
				continue
			}
			if _, seen := plannedDupes[item.Key]; seen {
				continue
			}
			if writer.uriPrefix == "" {
				writer.uriPrefix, err = duplicateResolvePreviewURI(ctx, writer.flags)
				if err != nil {
					return nil, err
				}
			}
			merge := planDuplicateResolveMerge(master, item, writer.uriPrefix, groupKeys)
			pending = append(pending, duplicateResolvePending{
				masterKey:       master.Key,
				dupKey:          item.Key,
				matcher:         matcher,
				mirrorChildren:  item.Children,
				groupKeys:       groupKeys,
				expectedVersion: item.Version,
				changes:         merge.previewChanges(),
			})
			plannedDupes[item.Key] = struct{}{}
			master = merge.project(master)
			if titles != nil {
				titles[master.Key] = stringFromMap(master.Data, "title")
			}
		}
		projected[master.Key] = master
	}

	// Allocate once so each closure can mark its own op as partial.
	// --max-changes still counts duplicate pairs, not their individual writes.
	ops := make([]mutation.Op, len(pending))
	for i, p := range pending {
		ops[i] = mutation.Op{
			ID:              "items.duplicates.resolve:" + p.masterKey + ":" + p.dupKey,
			Key:             p.dupKey,
			Kind:            duplicateResolveMergeKind,
			ExpectedVersion: p.expectedVersion,
			Changes:         p.changes,
			// A merge trashes the duplicate, so it is
			// destructive — require --allow-destructive (matches the capability
			// registry and the --allow-destructive help, which both name "merge").
			Destructive: true,
		}
		var effective []mutation.Change
		ops[i].Effective = func() []mutation.Change { return effective }
		ops[i].Apply = func() (string, any, error) {
			status, reason, landed, err := writer.apply(p)
			if status == "failed" && writer.firstFailure == nil {
				writer.firstFailure = err
			}
			effective = landed
			if status != "applied" && mutation.OpLanded(mutation.ResultItem{Status: status, Reason: reason}) {
				ops[i].Kind = duplicateResolveMergePartialKind
			}
			return status, reason, err
		}
	}
	return ops, nil
}

type duplicateResolveWriter struct {
	flags              *rootFlags
	client             *client.Client
	uriPrefix          string
	runID              string
	stop               context.CancelFunc
	barrier            error
	firstFailure       error
	checkpointSequence int
	// mirrorChecked and mirrorSkip cache the one identity check per run:
	// mirrorSkip names why the mirror must not take this run's rows.
	mirrorChecked  bool
	mirrorSkip     string
	mirrorWarnings []string
}

func (w *duplicateResolveWriter) checkpoint(p duplicateResolvePending, key, step string, changes []mutation.Change) error {
	if mutationOutcomeRecorder == nil {
		return nil
	}
	w.checkpointSequence++
	id := fmt.Sprintf("%s:%s:%s:%d", duplicateResolveOperation, p.masterKey, p.dupKey, w.checkpointSequence)
	op := mutation.Op{ID: id, Key: key, Kind: duplicateResolveMergePartialKind, Changes: changes, Destructive: true}
	item := mutation.ResultItem{OpID: id, Key: key, Status: "applied", Reason: map[string]any{
		"committed": true, "merge_target": p.masterKey, "duplicate": p.dupKey, "step": step,
	}}
	// The outer Apply has not returned yet. Bind this checkpoint to the
	// dispatch evidence the engine already observed inside that Apply.
	if target := recordedJournalTarget(w.runID); target != nil {
		target.mu.Lock()
		target.ops[id] = target.current
		target.mu.Unlock()
	}
	if err := mutationOutcomeRecorder(w.runID, duplicateResolveOperation, "apply", op, item); err != nil {
		w.barrier = preconditionErr(&journalBarrierError{err: fmt.Errorf(
			"the journal could not record confirmed %s for %s in run %s: %w", step, key, w.runID, err)})
		w.stop()
		return w.barrier
	}
	return nil
}

// keyReadsNotes reports whether the configured API key can read notes in scope.
func keyReadsNotes(ctx context.Context, cfg *config.Config, timeout time.Duration, scope duplicateResolveScope) (bool, error) {
	raw, err := fetchCurrentKeyMetadata(ctx, cfg, timeout)
	if err != nil {
		return false, err
	}
	type access struct {
		Library bool  `json:"library"`
		Notes   *bool `json:"notes"`
	}
	var meta struct {
		UserID json.Number `json:"userID"`
		Access struct {
			User   access            `json:"user"`
			Groups map[string]access `json:"groups"`
		} `json:"access"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false, fmt.Errorf("cannot read note permissions from keys/current: %w", err)
	}
	if scope.kind == "users" {
		user := meta.Access.User
		return meta.UserID.String() == scope.id && user.Library && user.Notes != nil && *user.Notes, nil
	}
	group, ok := meta.Access.Groups[scope.id]
	if !ok {
		group = meta.Access.Groups["all"]
	}
	// Group library access includes notes. Personal-library permissions have a
	// separate notes setting.
	return group.Library && (group.Notes == nil || *group.Notes), nil
}

// A successful children read is not evidence of note access: Zotero can omit
// unreadable notes. Check the key once before running any write operations.
func (w *duplicateResolveWriter) prepare(ctx context.Context) error {
	cfg, err := w.flags.loadConfig()
	if err != nil {
		return err
	}
	if cfg.AuthHeader() == "" {
		return preconditionErr(errMissingWriteKey)
	}
	scope := duplicateResolveScopeFromBase(strings.TrimSuffix(w.uriPrefix, "/items/"))
	canReadNotes, err := keyReadsNotes(ctx, cfg, w.flags.timeout, scope)
	if err != nil {
		return preconditionErr(fmt.Errorf("cannot verify note access before merging: %w", err))
	}
	if !canReadNotes {
		return preconditionErr(fmt.Errorf("the Zotero API key cannot read notes in %s/%s; no merges were applied", scope.kind, scope.id))
	}
	c, err := w.flags.newWriteClient()
	if err != nil {
		return err
	}
	if c.ResolveWriteBase != nil || duplicateResolveURIPrefix(c.BaseURL) != w.uriPrefix ||
		c.Config.APIKeyFingerprint() != cfg.APIKeyFingerprint() {
		return preconditionErr(errors.New("the Zotero write library or API key changed after planning the merge"))
	}
	w.client = c
	return nil
}

// The human summary prints counts only. Repeat partial-merge evidence as a
// warning so it reaches the operator even without JSON.
func duplicateResolveSurfacePartialWarnings(env *mutation.Envelope, runErr error) error {
	if env.Result == nil {
		return runErr
	}
	hadKnownPartialFailure := false
	for _, item := range env.Result.Items {
		if item.Status == "applied" || !mutation.OpLanded(item) {
			continue
		}
		detail, _ := item.Reason.(map[string]any)
		if message, ok := detail["message"].(string); ok {
			env.Warnings = append(env.Warnings, message)
		}
		if landed, ok := detail["changes_applied"].([]mutation.Change); ok && len(landed) > 0 && item.Status == "failed" {
			hadKnownPartialFailure = true
		}
	}
	if hadKnownPartialFailure && !isJournalBarrier(runErr) &&
		(errors.Is(runErr, mutation.ErrIncomplete) || errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)) {
		return degradedErr(runErr)
	}
	if env.Result.Summary.Conflicts > 0 && env.Result.Summary.Failed == 0 &&
		errors.Is(runErr, mutation.ErrIncomplete) && ExitCode(runErr) == 13 {
		// Fail-fast held back other ops only because of a conflict.
		return mutation.ErrIncomplete
	}
	return runErr
}

func duplicateResolveRows(ctx context.Context, db localQueryStore, includeDOI, includeTitle bool) ([]map[string]any, error) {
	rows := make([]map[string]any, 0)
	if includeDOI {
		doiRows, err := queryDuplicateDOIs(ctx, db)
		if err != nil {
			return nil, err
		}
		rows = append(rows, doiRows...)
	}
	if includeTitle {
		titleRows, err := queryDuplicateTitles(ctx, db)
		if err != nil {
			return nil, err
		}
		rows = append(rows, titleRows...)
	}
	return rows, nil
}

// Derive the citation URI from the same library path as the write client.
// The preview can resolve a key-bound user ID but must not save it to disk.
func duplicateResolvePreviewURI(ctx context.Context, flags *rootFlags) (string, error) {
	c, err := flags.newClient()
	if err != nil {
		return "", err
	}
	base := c.BaseURL
	if c.ResolveWriteBase != nil {
		group := writeGroupID(c.Config, flags.group)
		if group != "" || c.Config.UserID != "" {
			// Both values come from the same rules as resolveWebWriteBase;
			// there is no need to look up the key when we already know the ID.
			if group != "" {
				base = zoteroWebAPIBase + "/groups/" + group
			} else {
				base = zoteroWebAPIBase + "/users/" + c.Config.UserID
			}
		} else {
			base, err = resolveWebWriteBaseWithoutPersist(ctx, c.Config, group, flags.timeout)
			if err != nil {
				return "", preconditionErr(fmt.Errorf("cannot resolve the Zotero library ID for duplicate merge relations: %w", err))
			}
		}
	}
	if prefix := duplicateResolveURIPrefix(base); prefix != "" {
		return prefix, nil
	}
	return "", preconditionErr(errors.New("cannot resolve the Zotero library ID for duplicate merge relations; configure the Web API user ID or select a group"))
}

type duplicateResolveScope struct {
	kind string
	id   string
}

func duplicateResolveLibraryScope(kind, id string) duplicateResolveScope {
	if kind != "users" && kind != "groups" {
		return duplicateResolveScope{}
	}
	number, err := strconv.ParseUint(id, 10, 64)
	if err != nil || number == 0 {
		return duplicateResolveScope{}
	}
	return duplicateResolveScope{kind, strconv.FormatUint(number, 10)}
}

func duplicateResolveScopeFromBase(base string) duplicateResolveScope {
	u, err := url.Parse(base)
	if err != nil {
		return duplicateResolveScope{}
	}
	path := strings.TrimRight(u.Path, "/")
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 {
		return duplicateResolveScope{}
	}
	library, id := path[:slash], path[slash+1:]
	return duplicateResolveLibraryScope(library[strings.LastIndexByte(library, '/')+1:], id)
}

func duplicateResolveURIPrefix(base string) string {
	scope := duplicateResolveScopeFromBase(base)
	if scope.id == "" {
		return ""
	}
	return "http://zotero.org/" + scope.kind + "/" + scope.id + "/items/"
}

func duplicateResolveRowKeys(row map[string]any) ([]string, error) {
	raw := normalizeSQLValue(row["keys"])
	keys := []string{}
	switch v := raw.(type) {
	case string:
		if err := json.Unmarshal([]byte(v), &keys); err != nil {
			return nil, fmt.Errorf("parsing duplicate keys payload %q: %w", v, err)
		}
	case []string:
		keys = append(keys, v...)
	case []any:
		for _, item := range v {
			if key, ok := item.(string); ok && key != "" {
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func duplicateResolveItemsForKeys(db localQueryStore, keys []string, snapshots map[string]duplicateResolveItem, read duplicateResolveChildReader) ([]duplicateResolveItem, error) {
	items := make([]duplicateResolveItem, 0, len(keys))
	for _, key := range keys {
		if item, ok := snapshots[key]; ok {
			items = append(items, item)
			continue
		}
		raw, err := db.Get("items", key)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("duplicate item %s missing from local store", key)
		}
		if err != nil {
			return nil, fmt.Errorf("reading duplicate item %s: %w", key, err)
		}
		item, err := duplicateResolveItemFromRaw(key, raw)
		if err != nil {
			return nil, err
		}
		// Trashing through zotio (mirrorTrashedItem) adds a trash row but
		// keeps the live row until the next sync, so the payload alone can
		// read as live while the trash mirror already says otherwise.
		if !item.Deleted {
			_, trashErr := db.Get("items-trash", key)
			switch {
			case trashErr == nil:
				item.Deleted = true
			case !errors.Is(trashErr, store.ErrNotFound):
				return nil, fmt.Errorf("reading trash state of duplicate item %s: %w", key, trashErr)
			}
		}
		if !item.Deleted {
			if err := item.readChildren(read, duplicateResolveMirrorChildren); err != nil {
				return nil, err
			}
		}
		snapshots[key] = item
		items = append(items, item)
	}
	return items, nil
}

func duplicateResolveItemFromRaw(fallbackKey string, raw json.RawMessage) (duplicateResolveItem, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return duplicateResolveItem{}, fmt.Errorf("parsing duplicate item %s: %w", fallbackKey, err)
	}
	dataObj, ok := obj["data"].(map[string]any)
	if !ok {
		return duplicateResolveItem{}, fmt.Errorf("duplicate item %s missing data object", fallbackKey)
	}
	key := strings.TrimSpace(jsonStringFieldFromMap(obj, "key"))
	if key == "" {
		key = fallbackKey
	}
	collections, err := itemCollections(raw)
	if err != nil {
		return duplicateResolveItem{}, err
	}
	tags, err := itemDataTags(raw)
	if err != nil {
		return duplicateResolveItem{}, err
	}
	return duplicateResolveItem{
		Key:          key,
		Version:      duplicateResolveVersion(obj),
		Data:         dataObj,
		Collections:  collections,
		Tags:         tags,
		Completeness: duplicateResolveCompleteness(dataObj),
		HasDOI:       strings.TrimSpace(jsonStringFieldFromMap(obj, "DOI")) != "",
		Deleted:      duplicateResolveDeleted(obj),
	}, nil
}

func duplicateResolveMaster(items []duplicateResolveItem, plannedDupes map[string]struct{}) (duplicateResolveItem, bool) {
	candidates := make([]duplicateResolveItem, 0, len(items))
	for _, item := range items {
		if _, planned := plannedDupes[item.Key]; !planned {
			candidates = append(candidates, item)
		}
	}
	if len(candidates) == 0 {
		return duplicateResolveItem{}, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left.Completeness != right.Completeness {
			return left.Completeness > right.Completeness
		}
		if left.ReadingCount != right.ReadingCount {
			return left.ReadingCount > right.ReadingCount
		}
		if left.HasDOI != right.HasDOI {
			return left.HasDOI
		}
		if left.HasPDF != right.HasPDF {
			return left.HasPDF
		}
		return left.Key < right.Key
	})
	return candidates[0], true
}

// Mirrored child items can carry a boolean instead of the API's integer.
// Reject other shapes rather than treating an unknown deletion state as live.
type duplicateChildDeleted int

func (d *duplicateChildDeleted) UnmarshalJSON(raw []byte) error {
	switch string(raw) {
	case "true":
		*d = 1
	case "false":
		*d = 0
	default:
		return json.Unmarshal(raw, (*int)(d))
	}
	return nil
}

type duplicateResolveChild struct {
	Key     string `json:"key"`
	Version int    `json:"version"`
	Data    struct {
		ParentItem  string                `json:"parentItem"`
		ItemType    string                `json:"itemType"`
		ContentType string                `json:"contentType"`
		LinkMode    string                `json:"linkMode"`
		Filename    string                `json:"filename"`
		URL         string                `json:"url"`
		Path        string                `json:"path"`
		MD5         string                `json:"md5"`
		Note        string                `json:"note"`
		Deleted     duplicateChildDeleted `json:"deleted"`
	} `json:"data"`
	ReadingCount int  `json:"-"`
	NotesChecked bool `json:"-"`
	MirrorNotes  bool `json:"-"`
}

type duplicateResolveChildReader func(parent string, attachment bool) ([]duplicateResolveChild, error)

func duplicateResolveLocalChildren(ctx context.Context, db localQueryStore, parent string) ([]duplicateResolveChild, error) {
	// Same scope as the local items/children query, using the mirror's indexed
	// parent column so each candidate does not scan the entire library.
	rows, err := db.QueryContext(ctx, `SELECT child.data
FROM resources child
WHERE child.resource_type = 'items' AND child.parent_key = ?
	AND NOT EXISTS (SELECT 1 FROM resources trash WHERE trash.resource_type = 'items-trash' AND trash.id = child.id)
ORDER BY child.id`, parent)
	if err != nil {
		return nil, fmt.Errorf("listing mirrored children of %s: %w", parent, err)
	}
	defer rows.Close()
	var children []duplicateResolveChild
	for rows.Next() {
		var raw []byte
		var child duplicateResolveChild
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("reading mirrored child of %s: %w", parent, err)
		}
		if err := json.Unmarshal(raw, &child); err != nil {
			return nil, fmt.Errorf("decoding mirrored child of %s: %w", parent, err)
		}
		children = append(children, child)
	}
	return children, rows.Err()
}

var errDuplicateResolveLibraryChanged = errors.New("the library changed while checking children")

// All child lists must come from the same library version. A later page alone
// cannot fence children on earlier pages.
func duplicateResolveWebChildReader(c *client.Client, libraryVersion *int) duplicateResolveChildReader {
	return func(parent string, attachment bool) ([]duplicateResolveChild, error) {
		path := replacePathParam("/items/{itemKey}/children", "itemKey", parent)
		const pageSize = 100
		params := map[string]string{"limit": strconv.Itoa(pageSize), "includeTrashed": "1"}
		if attachment {
			params["itemType"] = "annotation || note"
		}
		var children []duplicateResolveChild
		var totals pageTotals
		seen := map[string]struct{}{}
		for start := 0; ; start += pageSize {
			params["start"] = strconv.Itoa(start)
			raw, version, total, err := c.GetWithVersionAndHeaderContext(c.Context(), path, params, "Total-Results")
			if err != nil {
				return nil, fmt.Errorf("listing children of %s on the write plane: %w", parent, err)
			}
			if version <= 0 {
				return nil, fmt.Errorf("listing children of %s returned no library version", parent)
			}
			if *libraryVersion != 0 && *libraryVersion != version {
				return nil, errDuplicateResolveLibraryChanged
			}
			*libraryVersion = version
			page, err := decodeListPage[duplicateResolveChild](raw, fmt.Sprintf("children of %s at start %d", parent, start))
			if err != nil {
				return nil, err
			}
			if err := totals.observe(total, start, len(page)); err != nil {
				return nil, fmt.Errorf("listing children of %s: %w", parent, err)
			}
			if !totals.verified() {
				return nil, fmt.Errorf("children of %s returned no Total-Results", parent)
			}
			for _, child := range page {
				if _, duplicate := seen[child.Key]; duplicate {
					return nil, fmt.Errorf("children of %s returned %s more than once", parent, child.Key)
				}
				seen[child.Key] = struct{}{}
			}
			children = append(children, page...)
			if len(page) < pageSize || len(children) == totals.total {
				if err := totals.finish(len(children)); err != nil {
					return nil, fmt.Errorf("listing children of %s: %w", parent, err)
				}
				sort.Slice(children, func(i, j int) bool { return children[i].Key < children[j].Key })
				return children, nil
			}
		}
	}
}

func (child duplicateResolveChild) stored() bool {
	return child.Data.LinkMode == "imported_file" || child.Data.LinkMode == "imported_url"
}

func (child duplicateResolveChild) supportsAnnotations() bool {
	if !child.stored() && child.Data.LinkMode != "linked_file" {
		return false
	}
	switch child.Data.ContentType {
	case "application/pdf", "application/epub+zip", "text/html", "application/xhtml+xml":
		return true
	}
	return false
}

type duplicateResolveChildScan int

const (
	duplicateResolveDirectChildren duplicateResolveChildScan = iota
	duplicateResolveWebChildren
	duplicateResolveMirrorChildren
)

func (item *duplicateResolveItem) readChildren(read duplicateResolveChildReader, scan duplicateResolveChildScan) error {
	children, err := read(item.Key, false)
	if err != nil {
		return err
	}
	for _, child := range children {
		if child.Data.Deleted != 0 {
			if item.TrashedChildren == nil {
				item.TrashedChildren = make(map[string]struct{})
			}
			item.TrashedChildren[child.Key] = struct{}{}
			continue
		}
		if child.Data.ParentItem != item.Key || !zoteroItemKeyRE.MatchString(child.Key) {
			return fmt.Errorf("children of %s contain an invalid or unrelated child %q", item.Key, child.Key)
		}
		switch child.Data.ItemType {
		case "note":
			item.ReadingCount++
		case "attachment":
			item.HasPDF = item.HasPDF || child.Data.ContentType == "application/pdf"
			if strings.TrimSpace(child.Data.Note) != "" {
				child.ReadingCount++
			}
			canInspect := child.supportsAnnotations()
			if scan == duplicateResolveMirrorChildren || (scan == duplicateResolveWebChildren && canInspect) {
				nested, err := read(child.Key, true)
				var apiErr *client.APIError
				switch {
				case err == nil:
					child.NotesChecked = canInspect
				case scan == duplicateResolveWebChildren && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest:
					// If the API refuses this attachment's child endpoint,
					// only moving the attachment can protect unseen notes.
				default:
					return err
				}
				for _, entry := range nested {
					if entry.Data.ParentItem != child.Key {
						return fmt.Errorf("children of attachment %s contain an unrelated child %q", child.Key, entry.Key)
					}
					if entry.Data.Deleted == 0 && (entry.Data.ItemType == "annotation" || entry.Data.ItemType == "note") {
						child.ReadingCount++
					}
				}
			}
			child.MirrorNotes = scan == duplicateResolveMirrorChildren && child.ReadingCount > 0
			item.ReadingCount += child.ReadingCount
		default:
			return fmt.Errorf("cannot merge %s: child %s has unexpected type %q", item.Key, child.Key, child.Data.ItemType)
		}
		item.Children = append(item.Children, child)
	}
	return nil
}

type duplicateResolveChildChange struct {
	Key         string `json:"key"`
	ItemType    string `json:"item_type"`
	Reason      string `json:"reason,omitempty"`
	OldParent   string `json:"old_parent,omitempty"`
	MatchingKey string `json:"matching_kept_attachment,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type duplicateResolveMove struct {
	child  duplicateResolveChild
	reason string
	detail string
}

type duplicateResolveMerge struct {
	patch       map[string]any
	keptChanges []mutation.Change
	moves       []duplicateResolveMove
	left        []duplicateResolveChildChange
	notes       []string
}

func planDuplicateResolveMerge(kept, dup duplicateResolveItem, uriPrefix string, groupKeys map[string]struct{}) duplicateResolveMerge {
	m := duplicateResolveMerge{patch: make(map[string]any)}
	add := func(field string, next, added, before any) {
		m.patch[field] = next
		m.keptChanges = append(m.keptChanges, mutation.Change{Field: field, Add: added, Remove: before})
	}
	dupType, keptType := stringFromMap(dup.Data, "itemType"), stringFromMap(kept.Data, "itemType")
	if resolveCiteKey(stringFromMap(dup.Data, "citationKey"), stringFromMap(dup.Data, "extra")) != "" {
		m.notes = append(m.notes, "The merge does not copy the duplicate's citation key.")
	}
	if dupType != keptType {
		m.notes = append(m.notes, fmt.Sprintf("The merge does not fill fields because the item types differ (%s and %s).", keptType, dupType))
	} else {
		fields := make([]string, 0, len(dup.Data))
		for field := range dup.Data {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		for _, field := range fields {
			next, before := dup.Data[field], kept.Data[field]
			switch field {
			case "key", "version", "itemType", "dateAdded", "dateModified", "collections", "tags", "relations", "deleted", "parentItem", "citationKey", "inPublications":
				continue
			case "creators":
				if duplicateResolveNonEmpty(next) && !duplicateResolveNonEmpty(before) {
					add(field, next, next, []any{})
				}
			default:
				if before != nil && before != "" {
					continue
				}
				if field == "extra" {
					next = duplicateResolveExtraWithoutCiteKey(stringFromMap(dup.Data, "extra"))
				}
				if duplicateResolveNonEmpty(next) {
					add(field, next, next, "")
				}
			}
		}
	}
	m.notes = append(m.notes, duplicateResolveDifferingFieldNotes(kept, dup)...)
	if next, added := duplicateResolveUnionStrings(kept.Collections, dup.Collections); len(added) > 0 {
		add("collections", next, added, nil)
	}
	if next, added := duplicateResolveUnionTags(kept.Tags, dup.Tags); len(added) > 0 {
		add("tags", next, duplicateResolveTagNames(added), nil)
	}
	nextRelations, added, removed, omitted := duplicateResolveRelations(kept, dup, uriPrefix, groupKeys)
	if len(added) > 0 || len(removed) > 0 {
		var additions, removals any
		if len(added) > 0 {
			additions = added
		}
		if len(removed) > 0 {
			removals = removed
		}
		add("relations", nextRelations, additions, removals)
	}
	for _, uri := range omitted {
		m.notes = append(m.notes, "Skip dc:relation link to another merge member: "+uri)
	}
	m.notes = append(m.notes, duplicateResolveUncopiedRelationNotes(kept, dup)...)
	m.planChildren(kept, dup)
	return m
}

func (m *duplicateResolveMerge) planChildren(kept, dup duplicateResolveItem) {
	for _, child := range dup.Children {
		switch {
		case child.Data.ItemType == "note":
			m.moves = append(m.moves, duplicateResolveMove{child: child, reason: "note"})
		case child.ReadingCount > 0:
			move := duplicateResolveMove{child: child, reason: "annotated_attachment"}
			if child.MirrorNotes && duplicateResolveMatchingAttachment(child, kept.Children) != "" {
				move.detail = "The mirror shows notes or annotations. Keep them even if the Web API does not show them."
			}
			m.moves = append(m.moves, move)
		default:
			match := duplicateResolveMatchingAttachment(child, kept.Children)
			if match == "" {
				m.moves = append(m.moves, duplicateResolveMove{child: child, reason: "attachment_not_on_kept_item"})
			} else if !child.NotesChecked {
				m.moves = append(m.moves, duplicateResolveMove{child: child, reason: "attachment_children_unverified",
					detail: "Both sources must confirm the attachment has no notes or annotations before it can stay."})
			} else {
				m.left = append(m.left, duplicateResolveChildChange{
					Key: child.Key, ItemType: "attachment", Reason: "left_with_duplicate", MatchingKey: match,
				})
			}
		}
	}
}

func duplicateResolveExtraWithoutCiteKey(extra string) string {
	if resolveCiteKey("", extra) == "" {
		return extra
	}
	lines := strings.Split(extra, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if resolveCiteKey("", line) == "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func duplicateResolveMatchingAttachment(child duplicateResolveChild, kept []duplicateResolveChild) string {
	for _, candidate := range kept {
		if candidate.Data.ItemType != "attachment" {
			continue
		}
		a, b := child.Data, candidate.Data
		switch {
		case child.stored() && candidate.stored():
			if a.MD5 != "" && b.MD5 != "" && strings.EqualFold(a.MD5, b.MD5) {
				return candidate.Key
			}
		case a.LinkMode == "linked_file" && b.LinkMode == a.LinkMode:
			if a.Path != "" && a.Path == b.Path {
				return candidate.Key
			}
		case a.LinkMode == "linked_url" && b.LinkMode == a.LinkMode:
			if a.Filename != "" && a.URL != "" && a.Filename == b.Filename && a.URL == b.URL {
				return candidate.Key
			}
		}
	}
	return ""
}

func duplicateResolveRelations(kept, dup duplicateResolveItem, prefix string, groupKeys map[string]struct{}) (map[string]any, map[string][]string, map[string][]string, []string) {
	base, _ := kept.Data["relations"].(map[string]any)
	source, _ := dup.Data["relations"].(map[string]any)
	next := maps.Clone(base)
	if next == nil {
		next = make(map[string]any)
	}
	added, removed := make(map[string][]string), make(map[string][]string)
	var omitted []string
	keptURI, dupURI := prefix+kept.Key, prefix+dup.Key
	// A relation names a library as well as a key: the merge drops or skips
	// only links into this library. A link to the same key in another library
	// is another item and is kept verbatim.
	keptTarget, _ := parseZoteroItemURIForms(keptURI, zoteroURIPublications)
	dupTarget, _ := parseZoteroItemURIForms(dupURI, zoteroURIPublications)
	inGroup := func(target zoteroItemRef) bool {
		_, found := groupKeys[target.Key]
		return target.Library != "" && target.Library == keptTarget.Library && (found || target == keptTarget || target == dupTarget)
	}
	for _, predicate := range []string{"dc:replaces", "dc:relation"} {
		var prior, incoming []string
		for _, uri := range duplicateResolveRelationValues(base[predicate]) {
			if target, _ := parseZoteroItemURIForms(uri, zoteroURIPublications); predicate == "dc:relation" && inGroup(target) {
				removed[predicate] = append(removed[predicate], uri)
			} else {
				prior = append(prior, uri)
			}
		}
		if predicate == "dc:replaces" {
			incoming = append(incoming, dupURI)
		}
		for _, uri := range duplicateResolveRelationValues(source[predicate]) {
			target, _ := parseZoteroItemURIForms(uri, zoteroURIPublications)
			if predicate == "dc:relation" && inGroup(target) {
				omitted = append(omitted, uri)
				continue
			}
			if target.Library != "" && (target == keptTarget || target == dupTarget) {
				continue
			}
			incoming = append(incoming, uri)
		}
		union, missing := duplicateResolveUnionStrings(prior, incoming)
		if len(missing) > 0 {
			added[predicate] = missing
		}
		if len(missing) > 0 || len(removed[predicate]) > 0 {
			if len(union) == 0 {
				delete(next, predicate)
			} else {
				next[predicate] = union
			}
		}
	}
	return next, added, removed, omitted
}

// The merge carries only dc:replaces and dc:relation. Name every other link the
// kept item does not already have, since it stays with the duplicate.
func duplicateResolveUncopiedRelationNotes(kept, dup duplicateResolveItem) []string {
	base, _ := kept.Data["relations"].(map[string]any)
	source, _ := dup.Data["relations"].(map[string]any)
	var notes []string
	for _, predicate := range slices.Sorted(maps.Keys(source)) {
		if predicate == "dc:replaces" || predicate == "dc:relation" {
			continue
		}
		_, missing := duplicateResolveUnionStrings(duplicateResolveRelationValues(base[predicate]), duplicateResolveRelationValues(source[predicate]))
		for _, uri := range missing {
			notes = append(notes, fmt.Sprintf("Skip %s link that the merge does not copy: %s", predicate, uri))
		}
	}
	return notes
}

func duplicateResolveRelationValues(value any) []string {
	switch v := value.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		uris := make([]string, 0, len(v))
		for _, entry := range v {
			if uri, ok := entry.(string); ok {
				uris = append(uris, uri)
			}
		}
		return uris
	}
	return nil
}

func (move duplicateResolveMove) evidence() duplicateResolveChildChange {
	return duplicateResolveChildChange{
		Key: move.child.Key, ItemType: move.child.Data.ItemType, Reason: move.reason, OldParent: move.child.Data.ParentItem, Detail: move.detail,
	}
}

func (m duplicateResolveMerge) previewChanges() []mutation.Change {
	changes := make([]mutation.Change, 0, len(m.keptChanges)+4)
	if len(m.moves) > 0 {
		moved := make([]duplicateResolveChildChange, 0, len(m.moves))
		for _, move := range m.moves {
			moved = append(moved, move.evidence())
		}
		changes = append(changes, mutation.Change{Field: "children_moved", Add: moved})
	}
	changes = append(changes, m.keptChanges...)
	if len(m.left) > 0 {
		changes = append(changes, mutation.Change{Field: "children_left_with_duplicate", Add: m.left})
	}
	if len(m.notes) > 0 {
		changes = append(changes, mutation.Change{Field: "notes", Add: m.notes})
	}
	return append(changes, mutation.Change{Field: "deleted", Add: 1})
}

func (m duplicateResolveMerge) project(kept duplicateResolveItem) duplicateResolveItem {
	kept.Data = maps.Clone(kept.Data)
	maps.Copy(kept.Data, m.patch)
	kept.Completeness = duplicateResolveCompleteness(kept.Data)
	kept.HasDOI = strings.TrimSpace(stringFromMap(kept.Data, "DOI")) != ""
	if values, ok := m.patch["collections"].([]string); ok {
		kept.Collections = values
	}
	if values, ok := m.patch["tags"].([]map[string]any); ok {
		kept.Tags = values
	}
	// Do not append onto the snapshot's backing array.
	kept.Children = slices.Grow(kept.Children[:len(kept.Children):len(kept.Children)], len(m.moves))
	for _, move := range m.moves {
		child := move.child
		child.Data.ParentItem = kept.Key
		kept.Children = append(kept.Children, child)
		kept.ReadingCount += child.ReadingCount
		if child.Data.ItemType == "note" {
			kept.ReadingCount++
		}
		kept.HasPDF = kept.HasPDF || child.Data.ContentType == "application/pdf"
	}
	return kept
}

type duplicateResolveSnapshot struct {
	kept, dup      duplicateResolveItem
	libraryVersion int
}

func (w *duplicateResolveWriter) readPair(p duplicateResolvePending, priorVersion int) (duplicateResolveSnapshot, string, error) {
	snap := duplicateResolveSnapshot{libraryVersion: priorVersion}
	read := duplicateResolveWebChildReader(w.client, &snap.libraryVersion)
	keptChildren := duplicateResolveItem{Key: p.masterKey}
	if err := keptChildren.readChildren(read, duplicateResolveDirectChildren); err != nil {
		return snap, "failed", err
	}
	// Read both parents between lists from the same library version.
	// A newer library version invalidates the whole snapshot.
	readItem := func(key string) (duplicateResolveItem, error) {
		path := replacePathParam("/items/{itemKey}", "itemKey", key)
		raw, version, err := w.client.GetWithVersion(path, map[string]string{"includeTrashed": "1"})
		if err != nil {
			return duplicateResolveItem{}, err
		}
		item, err := duplicateResolveItemFromRaw(key, raw)
		if err != nil {
			return item, err
		}
		if item.Key != key {
			return item, fmt.Errorf("requested item %s but the write plane returned %s", key, item.Key)
		}
		item.Version = version
		return item, nil
	}
	var err error
	snap.kept, err = readItem(p.masterKey)
	if err != nil {
		return snap, "failed", fmt.Errorf("could not confirm the kept item's state: %w", err)
	}
	if snap.kept.Deleted {
		return snap, "conflict", fmt.Errorf("merge target %s is in the trash", p.masterKey)
	}
	snap.dup, err = readItem(p.dupKey)
	if err != nil {
		return snap, "failed", fmt.Errorf("could not confirm the duplicate's state: %w", err)
	}
	if snap.dup.Deleted {
		relations, _ := snap.kept.Data["relations"].(map[string]any)
		if slices.Contains(duplicateResolveRelationValues(relations["dc:replaces"]), w.uriPrefix+p.dupKey) {
			return snap, "no_op", errors.New("duplicate is already merged and in the trash")
		}
		return snap, "conflict", fmt.Errorf("duplicate %s is in the trash without a replacement link to %s", p.dupKey, p.masterKey)
	}
	if !duplicateResolveStillMatches(snap.kept, snap.dup, p.matcher) {
		return snap, "conflict", fmt.Errorf("%s and %s no longer match their %s group on the write plane", p.masterKey, p.dupKey, p.matcher)
	}
	if snap.kept.Version <= 0 || snap.dup.Version <= 0 {
		return snap, "failed", fmt.Errorf("cannot merge %s into %s without a current write-plane version for both items", p.dupKey, p.masterKey)
	}
	snap.kept.Children, snap.kept.TrashedChildren = keptChildren.Children, keptChildren.TrashedChildren
	if err := snap.dup.readChildren(read, duplicateResolveWebChildren); err != nil {
		return snap, "failed", err
	}
	status, err := duplicateResolveCheckPlannedChildren(w.client, snap.kept, &snap.dup, p.mirrorChildren)
	return snap, status, err
}

func (w *duplicateResolveWriter) apply(p duplicateResolvePending) (string, any, []mutation.Change, error) {
	keptKey, dupKey := p.masterKey, p.dupKey
	var moved []duplicateResolveChildChange
	var landed []mutation.Change
	// mirrored holds, per object, the changes this pair confirmed on the write
	// plane: the rows the local mirror has to take afterwards.
	mirrored := map[string][]mutation.Change{}
	fail := func(step, status string, reason any, err error) (string, any, []mutation.Change, error) {
		detail, _ := reason.(map[string]any)
		if len(landed) == 0 && detail == nil {
			return status, err.Error(), nil, err
		}
		unknown := detail["outcome"] == "unknown"
		if detail == nil {
			detail = make(map[string]any)
		}
		detail["merge_target"], detail["duplicate"] = keptKey, dupKey
		detail["failed_step"] = step
		message := fmt.Sprintf("merge %s into %s: %s did not complete (%s): %v", dupKey, keptKey, step, status, err)
		if len(landed) > 0 {
			detail["committed"] = true
			detail["changes_applied"] = landed
			w.refreshMirror(p, mirrored)
		}
		if len(moved) > 0 {
			detail["children_moved"] = moved
			keys := make([]string, 0, len(moved))
			for _, child := range moved {
				keys = append(keys, child.Key)
			}
			message += "; moved children: " + strings.Join(keys, ", ")
		}
		if !unknown {
			message += "; this run did not trash the duplicate"
		}
		detail["message"] = message
		return status, detail, landed, err
	}
	step := "check merge items"
	var retryErr error
try:
	for range duplicateResolveAttempts {
		snap, status, err := w.readPair(p, 0)
		if errors.Is(err, errDuplicateResolveLibraryChanged) {
			step, retryErr = "check merge items", err
			continue
		}
		if err != nil {
			if status == "no_op" && len(landed) == 0 {
				return status, err.Error(), nil, nil
			}
			if status == "no_op" {
				status = "conflict"
			}
			return fail("check merge items", status, nil, err)
		}
		merge := planDuplicateResolveMerge(snap.kept, snap.dup, w.uriPrefix, p.groupKeys)
		version := snap.libraryVersion
		for _, move := range merge.moves {
			step = "move child " + move.child.Key
			next, reason, err := duplicateResolveGuardedWrite(w.client, move.child.Key, move.child.Version, version, map[string]any{"parentItem": keptKey})
			if isPreconditionFailed(err) {
				retryErr = err
				continue try
			}
			if err != nil {
				return fail(step, "failed", reason, err)
			}
			child := move.evidence()
			moved = append(moved, child)
			if len(moved) == 1 {
				landed = append(landed, mutation.Change{Field: "children_moved"})
			}
			landed[0].Add = moved
			childMove := []mutation.Change{{Field: "parentItem", Remove: child.OldParent, Add: keptKey}}
			mirrored[move.child.Key] = childMove
			if err := w.checkpoint(p, move.child.Key, "move child", childMove); err != nil {
				return fail("record child move", "failed", nil, err)
			}
			if next <= version {
				retryErr = errors.New("the confirmed child move returned no newer library version")
				continue try
			}
			version = next
		}
		if len(merge.patch) > 0 {
			step = "update kept item"
			next, reason, err := duplicateResolveGuardedWrite(w.client, keptKey, snap.kept.Version, version, merge.patch)
			if isPreconditionFailed(err) {
				retryErr = err
				continue
			}
			if err != nil {
				return fail(step, "failed", reason, err)
			}
			landed = append(landed, merge.keptChanges...)
			mirrored[keptKey] = merge.keptChanges
			if err := w.checkpoint(p, keptKey, step, merge.keptChanges); err != nil {
				return fail("record kept-item update", "failed", nil, err)
			}
			version = next
		}
		if status, reason, err := w.finishTrash(p, snap.dup.Version, version); err != nil {
			return fail("trash duplicate", status, reason, err)
		}
		trash := mutation.Change{Field: "deleted", Add: 1}
		landed = append(landed, trash)
		mirrored[dupKey] = []mutation.Change{trash}
		// The trash landed even if recording it fails. Stop later writes,
		// but report the confirmed merge so the final journal can recover it.
		_ = w.checkpoint(p, dupKey, "trash duplicate", []mutation.Change{trash})
		w.refreshMirror(p, mirrored)
		return "applied", map[string]any{
			"committed": true, "merge_target": keptKey, "duplicate": dupKey,
		}, landed, nil
	}
	return fail(step, "conflict", nil, fmt.Errorf("could not validate the merge after %d checks: %w", duplicateResolveAttempts, retryErr))
}

// duplicateResolveMirrorBatch is the Web API's limit on keys per keyed read.
const duplicateResolveMirrorBatch = 50

// refreshMirror makes the local mirror show what one pair's merge changed on
// the write plane, so a preview or a local read before the next sync does not
// offer the merged pair again or list the moved children under the trashed
// duplicate. Every changed object is read back from the Web API first and
// stored as that copy, never as a local projection of the patch: the server
// applied the merge, so only its copy is the merged row. A trashed copy also
// goes into the trash mirror, and the live row keeps its deleted flag, as
// mirrorTrashedItem leaves it, so `items get` still resolves the key.
//
// The rows take the path of every other write-through (recordMirroredWrite):
// no version, because Web API versions do not order rows from the desktop
// plane, and a pending-write marker that holds the confirmed changes until a
// sync lists the objects (ADR 0007, ADR 0013).
//
// A failed read leaves every row of the pair as it was and adds one warning.
// Rows are written only to a mirror of the library the merge wrote to.
func (w *duplicateResolveWriter) refreshMirror(p duplicateResolvePending, changes map[string][]mutation.Change) {
	// Only the production entry points maintain the mirror (classifyWritePlaneAbsence).
	if mirrorWriteThrough == nil || len(changes) == 0 {
		return
	}
	warn := func(err error) {
		w.mirrorWarnings = append(w.mirrorWarnings, fmt.Sprintf(
			"the local mirror was not updated for the merge of %s into %s: %v; run '%s' to refresh it",
			p.dupKey, p.masterKey, err, libraryScopedCommand(w.flags, "zotio sync")))
	}
	db, err := openExistingStoreForWrite(context.Background(), "zotio")
	if err != nil {
		warn(fmt.Errorf("opening the local mirror: %w", err))
		return
	}
	if db == nil {
		return // planning needed a mirror; one removed since has nothing to update
	}
	defer db.Close()
	if !w.mirrorWritable(db) {
		return
	}
	keys := slices.Sorted(maps.Keys(changes))
	rows, err := w.readMergedRows(keys)
	if err != nil {
		warn(err)
		return
	}
	for _, key := range keys {
		if err := duplicateResolveMirrorRow(db, key, rows[key], changes[key]); err != nil {
			warn(fmt.Errorf("storing %s: %w", key, err))
			return
		}
	}
}

// mirrorWritable checks once per run that the mirror holds exactly the library
// the merges are written to. A mirror of another account or library, or one
// that records no library, must not take rows read from this one.
func (w *duplicateResolveWriter) mirrorWritable(db *store.Store) bool {
	if w.mirrorChecked {
		return w.mirrorSkip == ""
	}
	w.mirrorChecked = true
	target := writeClientLibrary(w.client)
	libraries, err := mirrorLibraryIdentities(localQueryStore{Store: db})
	switch {
	case err != nil:
		w.mirrorSkip = err.Error()
	case target == "":
		w.mirrorSkip = "the library the merges were written to is unknown"
	case len(libraries) == 0:
		w.mirrorSkip = "the local mirror records no library"
	case len(libraries) > 1 || libraries[0] != target:
		w.mirrorSkip = fmt.Sprintf("the local mirror holds library %s, but the merges were written to %s", strings.Join(libraries, ", "), target)
	}
	if w.mirrorSkip != "" {
		w.mirrorWarnings = append(w.mirrorWarnings, fmt.Sprintf(
			"the local mirror was not updated with this run's merges: %s; run '%s' to refresh it",
			w.mirrorSkip, libraryScopedCommand(w.flags, "zotio sync")))
	}
	return w.mirrorSkip == ""
}

// readMergedRows reads the current copy of every key from the write plane,
// duplicateResolveMirrorBatch keys per request, trash included. It fails
// unless each key comes back exactly once as an item object. The read
// outlives a stopped run for a bounded time: the writes it reflects landed.
func (w *duplicateResolveWriter) readMergedRows(keys []string) (map[string]json.RawMessage, error) {
	rows := make(map[string]json.RawMessage, len(keys))
	for start := 0; start < len(keys); start += duplicateResolveMirrorBatch {
		batch := keys[start:min(start+duplicateResolveMirrorBatch, len(keys))]
		ctx, cancel := context.WithTimeout(context.WithoutCancel(w.client.Context()), 30*time.Second)
		raw, _, err := w.client.GetFromWriteBaseWithVersionContext(ctx, "/items", map[string]string{
			"itemKey": strings.Join(batch, ","), "includeTrashed": "1", "limit": strconv.Itoa(len(batch)),
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("reading the merged items from the Web API: %w", err)
		}
		page, err := decodeListPage[json.RawMessage](raw, "the merged items")
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			var head struct {
				Key  string         `json:"key"`
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(row, &head); err != nil || head.Data == nil {
				return nil, errors.New("the Web API returned a merged item that is not an item object")
			}
			if !slices.Contains(batch, head.Key) {
				return nil, fmt.Errorf("the Web API returned unrequested item %q", head.Key)
			}
			if _, seen := rows[head.Key]; seen {
				return nil, fmt.Errorf("the Web API returned %s more than once", head.Key)
			}
			rows[head.Key] = row
		}
	}
	for _, key := range keys {
		if rows[key] == nil {
			return nil, fmt.Errorf("the Web API did not return %s", key)
		}
	}
	return rows, nil
}

// duplicateResolveMirrorRow stores one item read back after a merge.
func duplicateResolveMirrorRow(db *store.Store, key string, raw json.RawMessage, changes []mutation.Change) error {
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	dropStaleItemVersion(item)
	row, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if duplicateResolveDeleted(item) {
		if _, err := db.UpsertKeyed("items-trash", []string{key}, []json.RawMessage{row}); err != nil {
			return err
		}
	}
	return recordMirroredWrite(db, key, row, changes, false)
}

func duplicateResolveStillMatches(kept, dup duplicateResolveItem, matcher string) bool {
	titleK, titleD := stringFromMap(kept.Data, "title"), stringFromMap(dup.Data, "title")
	if matcher == "doi" {
		doiK := strings.ToLower(normalizeDOI(strings.TrimSpace(stringFromMap(kept.Data, "DOI"))))
		doiD := strings.ToLower(normalizeDOI(strings.TrimSpace(stringFromMap(dup.Data, "DOI"))))
		return doiArgPattern.MatchString(doiK) && doiK == doiD && normalizeExactTitle(titleK) == normalizeExactTitle(titleD)
	}
	// Title detection uses SQLite LOWER(TRIM(title)) and groups by item type.
	return matcher == "title" && strings.Trim(titleK, " ") != "" &&
		savedSearchASCIILower(strings.Trim(titleK, " ")) == savedSearchASCIILower(strings.Trim(titleD, " ")) &&
		stringFromMap(kept.Data, "itemType") == stringFromMap(dup.Data, "itemType")
}

func duplicateResolveCheckPlannedChildren(c *client.Client, kept duplicateResolveItem, dup *duplicateResolveItem, expected []duplicateResolveChild) (string, error) {
	current := make(map[string]*duplicateResolveChild, len(dup.Children))
	for i := range dup.Children {
		child := &dup.Children[i]
		current[child.Key] = child
	}
	mirror := make(map[string]duplicateResolveChild, len(expected))
	for _, child := range expected {
		mirror[child.Key] = child
	}
	for _, child := range current {
		local, found := mirror[child.Key]
		child.NotesChecked = child.NotesChecked && found && local.NotesChecked
		if local.ReadingCount > child.ReadingCount {
			child.ReadingCount = local.ReadingCount
		}
		child.MirrorNotes = local.ReadingCount > 0
	}
	for _, child := range expected {
		key := child.Key
		if current[key] != nil || slices.ContainsFunc(kept.Children, func(child duplicateResolveChild) bool { return child.Key == key }) {
			continue
		}
		_, trashedUnderKept := kept.TrashedChildren[key]
		_, trashedUnderDup := dup.TrashedChildren[key]
		if trashedUnderKept || trashedUnderDup {
			continue
		}
		path := replacePathParam("/items/{itemKey}", "itemKey", key)
		raw, _, err := c.GetWithVersion(path, map[string]string{"includeTrashed": "1"})
		var apiErr *client.APIError
		switch {
		case err == nil:
			var item map[string]any
			if err := json.Unmarshal(raw, &item); err != nil {
				return "failed", fmt.Errorf("reading current state of child %s: %w", key, err)
			}
			data, _ := item["data"].(map[string]any)
			parent := stringFromMap(data, "parentItem")
			if item["key"] == key && (duplicateResolveDeleted(item) ||
				(parent != "" && parent != kept.Key && parent != dup.Key)) {
				continue
			}
		case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound:
			// Missing is not proof the child was trashed.
		default:
			return "failed", fmt.Errorf("checking child %s on the write plane: %w", key, err)
		}
		return "conflict", fmt.Errorf("child %s is in the mirror but not under %s or %s on the write plane; sync Zotero desktop and preview again", key, dup.Key, kept.Key)
	}
	return "", nil
}

func (w *duplicateResolveWriter) finishTrash(p duplicateResolvePending, dupVersion, priorVersion int) (string, any, error) {
	for range duplicateResolveAttempts {
		snap, status, err := w.readPair(p, priorVersion)
		priorVersion = 0 // A retry must validate a fresh snapshot.
		if errors.Is(err, errDuplicateResolveLibraryChanged) {
			continue
		}
		if err != nil {
			if status == "no_op" {
				status = "conflict"
			}
			return status, nil, err
		}
		if snap.dup.Version != dupVersion {
			return "conflict", nil, fmt.Errorf("duplicate %s changed during the merge", p.dupKey)
		}
		remaining := planDuplicateResolveMerge(snap.kept, snap.dup, w.uriPrefix, p.groupKeys)
		if len(remaining.moves) > 0 {
			return "conflict", nil, fmt.Errorf("child %s still needs to move; duplicate %s remains live", remaining.moves[0].child.Key, p.dupKey)
		}
		if len(remaining.patch) > 0 {
			return "conflict", nil, fmt.Errorf("kept item %s changed while merging; duplicate %s remains live", p.masterKey, p.dupKey)
		}
		_, reason, err := duplicateResolveGuardedWrite(w.client, p.dupKey, dupVersion, snap.libraryVersion, map[string]any{"deleted": 1})
		if err == nil {
			return "applied", reason, nil
		}
		if !isPreconditionFailed(err) {
			return "failed", reason, err
		}
	}
	return "conflict", nil, fmt.Errorf("the library changed during each trash check; this run did not trash %s", p.dupKey)
}

func duplicateResolveGuardedWrite(c *client.Client, key string, objectVersion, libraryVersion int, fields map[string]any) (int, any, error) {
	if objectVersion <= 0 || libraryVersion <= 0 {
		return 0, nil, fmt.Errorf("cannot update %s without current item and library versions", key)
	}
	path := replacePathParam("/items/{itemKey}", "itemKey", key)
	reconcile := func(writeErr error) (int, any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), 5*time.Second)
		defer cancel()
		current, version, readErr := c.GetFromWriteBaseWithVersionContext(ctx, path, map[string]string{"includeTrashed": "1"})
		if readErr == nil && duplicateResolveReconciledRelations(current, fields) {
			return 0, map[string]any{"reconciled": true, "observed_version": version}, nil
		}
		_, reason, err := classifyReconciledPatch(path, fields, current, version, writeErr, readErr)
		return 0, reason, err
	}
	body := maps.Clone(fields)
	body["key"], body["version"] = key, objectVersion
	// A collection POST can guard the library with a header and the item
	// with its own version. A keyed PATCH guards only the item.
	raw, _, headers, err := c.PostWithResponseHeaders("/items", []map[string]any{body},
		map[string]string{"If-Unmodified-Since-Version": strconv.Itoa(libraryVersion)})
	if err != nil {
		if client.IsAmbiguousWriteError(err) {
			return reconcile(err)
		}
		return 0, nil, err
	}
	if err := checkBatchEnvelope(raw, 1); err != nil {
		return reconcile(err)
	}
	if failure, ok := decodeBatchWriteResponse(raw).Failed["0"]; ok {
		if failure.Malformed {
			return reconcile(errors.New(failure.detail("0")))
		}
		return 0, nil, &client.APIError{StatusCode: failure.Code, Body: failure.Message}
	}
	var confirmed struct {
		Success    map[string]string `json:"success"`
		Successful map[string]struct {
			Key string `json:"key"`
		} `json:"successful"`
		Synthetic bool `json:"__pp_verify_synthetic__"`
	}
	if err := json.Unmarshal(raw, &confirmed); err != nil {
		return reconcile(fmt.Errorf("reading write outcome: %w", err))
	}
	if confirmed.Synthetic && cliutil.IsVerifyEnv() && !cliutil.IsVerifyLiveHTTPEnv() {
		return libraryVersion + 1, nil, nil
	}
	success, full := confirmed.Success["0"], confirmed.Successful["0"].Key
	if (success != "" && success != key) || (full != "" && full != key) || (success == "" && full == "") {
		return reconcile(fmt.Errorf("the response did not confirm a change to %s", key))
	}
	version, _ := strconv.Atoi(headers.Get("Last-Modified-Version"))
	return version, nil, nil
}

// Zotero can serialize a one-element relation list as a string. Recognize
// that representation only when every other requested field also matches.
func duplicateResolveReconciledRelations(current json.RawMessage, fields map[string]any) bool {
	wanted, ok := fields["relations"].(map[string]any)
	if !ok {
		return false
	}
	var envelope struct {
		Data struct {
			Relations map[string]any `json:"relations"`
		} `json:"data"`
	}
	if err := json.Unmarshal(current, &envelope); err != nil {
		return false
	}
	if !maps.EqualFunc(wanted, envelope.Data.Relations, func(a, b any) bool {
		left := slices.Clone(duplicateResolveRelationValues(a))
		right := slices.Clone(duplicateResolveRelationValues(b))
		slices.Sort(left)
		slices.Sort(right)
		return slices.Equal(left, right)
	}) {
		return false
	}
	other := maps.Clone(fields)
	delete(other, "relations")
	matched, err := requestedPatchFieldsMatch(current, other)
	return err == nil && matched
}

func duplicateResolveUnionStrings(base, add []string) ([]string, []string) {
	seen := make(map[string]struct{}, len(base)+len(add))
	out := make([]string, 0, len(base)+len(add))
	for _, value := range base {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	missing := []string{}
	for _, value := range add {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
		missing = append(missing, value)
	}
	return out, missing
}

// duplicateResolveUnionTags adds the tags base lacks. A tag that is manual on
// either side ends up manual, as in tags rename: an automatic one can be pruned.
func duplicateResolveUnionTags(base, add []map[string]any) ([]map[string]any, []map[string]any) {
	seen := make(map[string]int, len(base)+len(add)) // name to index in out
	out := copyItemTags(base)
	for i, tagObj := range out {
		if tagName, ok := tagObj["tag"].(string); ok && tagName != "" {
			seen[tagName] = i
		}
	}
	missing := []map[string]any{}
	for _, tagObj := range add {
		tagName, ok := tagObj["tag"].(string)
		if !ok || tagName == "" {
			continue
		}
		if i, ok := seen[tagName]; ok {
			if itemTagType(out[i]) != 0 && itemTagType(tagObj) == 0 {
				delete(out[i], "type")
				missing = append(missing, out[i])
			}
			continue
		}
		seen[tagName] = len(out)
		copyObj := copyItemTag(tagObj)
		out = append(out, copyObj)
		missing = append(missing, copyObj)
	}
	return out, missing
}

func duplicateResolveTagNames(tags []map[string]any) []string {
	names := make([]string, 0, len(tags))
	for _, tagObj := range tags {
		if tagName, ok := tagObj["tag"].(string); ok && tagName != "" {
			names = append(names, tagName)
		}
	}
	return names
}

func duplicateResolveCompleteness(data map[string]any) int {
	count := 0
	for _, value := range data {
		if duplicateResolveNonEmpty(value) {
			count++
		}
	}
	return count
}

func duplicateResolveNonEmpty(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func duplicateResolveVersion(obj map[string]any) int {
	values := []any{obj["version"]}
	if dataObj, ok := obj["data"].(map[string]any); ok {
		values = append(values, dataObj["version"])
	}
	for _, value := range values {
		switch v := value.(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			if n, err := strconv.Atoi(v.String()); err == nil {
				return n
			}
		}
	}
	return 0
}

func duplicateResolveDeleted(obj map[string]any) bool {
	if duplicateResolveTruthy(obj["deleted"]) {
		return true
	}
	if dataObj, ok := obj["data"].(map[string]any); ok {
		return duplicateResolveTruthy(dataObj["deleted"])
	}
	return false
}

func duplicateResolveTruthy(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case int:
		return v != 0
	case string:
		return v == "1" || strings.EqualFold(v, "true")
	default:
		return false
	}
}

func itemsDuplicatesResolveSingleLine(env mutation.Envelope) string {
	if env.Mode == "apply" && env.Result != nil {
		return fmt.Sprintf("resolved %d duplicate(s); %d no-op; %d conflict(s); %d failed", env.Result.Summary.Applied, env.Result.Summary.NoOp, env.Result.Summary.Conflicts, env.Result.Summary.Failed)
	}
	return fmt.Sprintf("would resolve %d duplicate(s)", env.Plan.Summary.Planned)
}

func duplicateResolvePrintPreview(out io.Writer, ops []mutation.Op, titles map[string]string) {
	for _, op := range ops {
		kept, _, _ := strings.Cut(strings.TrimPrefix(op.ID, "items.duplicates.resolve:"), ":")
		fmt.Fprintf(out, "\nKeep %s %q; merge and trash %s\n", kept, SanitizeForTerminal(titles[kept]), op.Key)
		for _, change := range op.Changes {
			switch change.Field {
			case "children_moved", "children_left_with_duplicate":
				for _, child := range change.Add.([]duplicateResolveChildChange) {
					if change.Field == "children_moved" {
						fmt.Fprintf(out, "  Move %s %s: %s\n", child.ItemType, child.Key, child.Reason)
						if child.Detail != "" {
							fmt.Fprintf(out, "    %s\n", child.Detail)
						}
					} else {
						fmt.Fprintf(out, "  Leave %s %s with duplicate; matches kept attachment %s\n", child.ItemType, child.Key, child.MatchingKey)
					}
				}
			case "relations":
				if change.Add != nil {
					data, _ := json.Marshal(change.Add)
					fmt.Fprintf(out, "  Add relations: %s\n", data)
				}
				if change.Remove != nil {
					data, _ := json.Marshal(change.Remove)
					fmt.Fprintf(out, "  Remove relations: %s\n", data)
				}
			case "notes":
				for _, note := range change.Add.([]string) {
					fmt.Fprintf(out, "  %s\n", SanitizeForTerminal(note))
				}
			case "deleted":
				// The heading already names the item to trash.
			default:
				field := SanitizeForTerminal(change.Field)
				add, _ := json.Marshal(change.Add)
				if change.Remove != nil {
					before, _ := json.Marshal(change.Remove)
					fmt.Fprintf(out, "  Fill %s: %s -> %s\n", field, before, add)
				} else {
					fmt.Fprintf(out, "  Add %s: %s\n", field, add)
				}
			}
		}
	}
}
