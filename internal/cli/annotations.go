// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/store"
)

func newAnnotationsCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "annotations",
		Short: "Search and export annotations from your Zotero library",
	}
	cmd.AddCommand(newAnnotationsExportCmd(flags))
	cmd.AddCommand(newAnnotationsTimelineCmd(flags))
	cmd.AddCommand(newAnnotationsSearchCmd(flags))
	return cmd
}

// annotationScopeExpr lowers --scope and the legacy cohort flags of one
// annotations command to a single scope expression ("" means the whole
// library). The legacy flags stay supported: with no --scope they join into an
// intersection, and with --scope they must name a cohort the scope already
// requires.
func annotationScopeExpr(flagScope string, sugar ...scopeSugarFlag) (string, error) {
	expr, err := reconcileScopeFlags(flagScope, sugar...)
	if err != nil || expr != "" {
		return expr, err
	}
	arms := make([]string, 0, len(sugar))
	for _, s := range sugar {
		if s.set {
			arms = append(arms, s.expr)
		}
	}
	return strings.Join(arms, scopeAndToken), nil
}

// validateAnnotationScope parses a scope expression and checks its key arms,
// so a malformed scope exits 2 before any read.
func validateAnnotationScope(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	spec, err := parseScopeSpec(expr)
	if err != nil {
		return err
	}
	return validateScopeKeys(spec)
}

// annotationReadQuery describes one annotation read shared by export and
// timeline. Scope selects top-level items: --item and --collection and every
// other arm name the item that owns the annotations, never the attachment that
// holds them.
type annotationReadQuery struct {
	Scope       string
	Limit       int
	Since       time.Time
	HasSince    bool
	NewestFirst bool
	// WantExtent asks whether Limit cut the answer, and out of how many.
	WantExtent bool
}

// annotationRow is one annotation with the top-level item that owns it. Owner
// is nil when that item could not be read (for example a deleted parent).
type annotationRow struct {
	Summary annotationSummary
	Owner   map[string]any
}

type annotationReadResult struct {
	Rows []annotationRow
	Prov DataProvenance
	// Extent is set only when the query asked for it (WantExtent).
	Extent annotationExtent
}

type annotationCohortItem struct {
	Key  string
	Item map[string]any
}

// annotationReader reads annotations through the same source rule as every
// read command: --data-source auto tries the live API first and serves the
// local mirror when Zotero is unreachable. The first read picks the source for
// the whole run (pinDataSource).
type annotationReader struct {
	cmd   *cobra.Command
	flags *rootFlags
	c     *client.Client

	mu   sync.Mutex
	read *rootFlags
	prov DataProvenance
}

func newAnnotationReader(cmd *cobra.Command, flags, readFlags *rootFlags, c *client.Client) *annotationReader {
	return &annotationReader{cmd: cmd, flags: flags, c: c, read: readFlags}
}

func (r *annotationReader) current() *rootFlags {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.read
}

func (r *annotationReader) observe(prov DataProvenance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prov.Source == "" {
		r.prov = prov
		r.read = pinDataSource(r.read, prov.Source)
	}
	// Reads that started before the pin can still disagree.
	if prov.Source != r.prov.Source {
		return errSourceChanged()
	}
	return nil
}

// pinDataSource holds the later reads of one answer to the source that served
// the first. Mirror rows and offsets do not continue live ones, so under
// --data-source auto a mirror answer pins the mirror. A live one stays in auto,
// which keeps refreshing the mirror, and the caller refuses a later fallback
// (errSourceChanged).
func pinDataSource(flags *rootFlags, source string) *rootFlags {
	if flags.dataSource != "auto" {
		return flags
	}
	pinned := *flags
	if source == "local" {
		pinned.dataSource = source
	} else {
		// The fallback is refused, so its note would mislead.
		pinned.quiet = true
	}
	return &pinned
}

func errSourceChanged() error {
	return preconditionErr(errors.New("Zotero's API became unreachable during the read, and the mirror does not continue it; rerun, or use --data-source local"))
}

// provenance reports where the answer came from. A run that read nothing
// beyond the local mirror's scope arms is local.
func (r *annotationReader) provenance() DataProvenance {
	r.mu.Lock()
	defer r.mu.Unlock()
	prov := r.prov
	if prov.Source == "" {
		prov = DataProvenance{Source: "local", Reason: "scope_mirror"}
	}
	prov.ResourceType = "annotations"
	return prov
}

func (r *annotationReader) get(ctx context.Context, resourceType, path string, params map[string]string) (json.RawMessage, error) {
	data, prov, err := resolveRead(ctx, r.c, r.current(), resourceType, false, path, params, nil)
	if err != nil {
		return nil, err
	}
	return data, r.observe(prov)
}

// fetchAll reads a list page by page, up to maxItems (0 for all). A page from
// another source than the run's first read is refused at once: its offsets do
// not continue the earlier pages.
func (r *annotationReader) fetchAll(ctx context.Context, path string, params map[string]string, maxItems int) ([]map[string]any, error) {
	all := make([]map[string]any, 0)
	var prev json.RawMessage
	for maxItems == 0 || len(all) < maxItems {
		flags := r.current()
		pageSize := zoteroPageMax
		if flags.dataSource == "local" {
			// The mirror can serve the remaining window in one query. Repeated
			// offsets would sort and scan the same library for each page.
			pageSize = maxItems
			if maxItems > 0 {
				pageSize -= len(all)
			}
		} else if maxItems > 0 {
			pageSize = min(pageSize, maxItems-len(all))
		}
		pageParams := cloneStringMap(params)
		pageParams["limit"] = strconv.Itoa(pageSize)
		pageParams["start"] = strconv.Itoa(len(all))
		data, prov, err := resolveRead(ctx, r.c, flags, "items", false, path, pageParams, nil)
		if err != nil {
			return nil, err
		}
		if err := r.observe(prov); err != nil {
			return nil, err
		}
		if repeatedPage(prev, data) {
			return nil, apiErr(fmt.Errorf("pagination for %s ignored start %d", path, len(all)))
		}
		prev = data
		items, err := decodeZoteroItems(data)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if pageSize == 0 || len(items) < pageSize {
			break
		}
	}
	if maxItems > 0 && len(all) > maxItems {
		all = all[:maxItems]
	}
	return all, nil
}

func decodeZoteroItem(data json.RawMessage) (map[string]any, error) {
	var item map[string]any
	if err := json.Unmarshal(data, &item); err != nil {
		return nil, apiErr(fmt.Errorf("expected a Zotero item object: %w", err))
	}
	if item == nil {
		return nil, apiErr(fmt.Errorf("expected a Zotero item object, got null"))
	}
	return item, nil
}

// collect reads the annotations a query selects. A restricted scope walks
// down from each top-level item through its attachments to their annotations;
// an unrestricted query lists annotations directly, newest first, and then
// looks up the owners of the rows it keeps.
func (r *annotationReader) collect(ctx context.Context, q annotationReadQuery) (annotationReadResult, error) {
	cohort, restricted, err := r.resolveCohort(ctx, q.Scope)
	if err != nil {
		return annotationReadResult{}, err
	}
	var rows []annotationRow
	if restricted {
		rows, err = r.cohortRows(ctx, cohort)
	} else {
		rows, err = r.libraryRows(ctx, q)
	}
	if err != nil {
		return annotationReadResult{}, err
	}
	if q.HasSince {
		kept := rows[:0]
		for _, row := range rows {
			added, perr := parseZoteroTime(row.Summary.DateAdded)
			if perr != nil || !added.After(q.Since) {
				continue
			}
			kept = append(kept, row)
		}
		rows = kept
	}
	if q.NewestFirst {
		rows = sortByAnnotationInstantDesc(rows, func(row annotationRow) annotationSummary { return row.Summary })
	}
	var extent annotationExtent
	if q.WantExtent {
		found := len(rows)
		extent = annotationExtent{Truncated: q.Limit > 0 && found > q.Limit, Total: &found}
		if extent.Truncated && !restricted && !q.HasSince {
			// libraryRows stopped one row past the limit.
			extent.Total = r.libraryTotal(ctx, q.Limit)
		}
	}
	if q.Limit > 0 && len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	if !restricted {
		rows, err = r.attachOwners(ctx, rows)
		if err != nil {
			return annotationReadResult{}, err
		}
	}
	return annotationReadResult{Rows: rows, Prov: r.provenance(), Extent: extent}, nil
}

func (r *annotationReader) libraryRows(ctx context.Context, q annotationReadQuery) ([]annotationRow, error) {
	// The requested limit is applied after the client-side --since filter, so
	// page the full set when a filter is active instead of capping the fetch
	// at the first page.
	maxItems := q.Limit
	if q.HasSince {
		maxItems = 0
	}
	if q.WantExtent && maxItems > 0 && maxItems < math.MaxInt {
		maxItems++ // one more row tells a cut list from a complete one
	}
	items, err := r.fetchAll(ctx, "/items", map[string]string{
		"itemType":  "annotation",
		"sort":      "dateAdded",
		"direction": "desc",
	}, maxItems)
	if err != nil {
		return nil, classifyAPIError(err, r.flags)
	}
	summaries := annotationSummariesFromItems(items)
	rows := make([]annotationRow, 0, len(summaries))
	for _, summary := range summaries {
		rows = append(rows, annotationRow{Summary: summary})
	}
	return rows, nil
}

func (r *annotationReader) cohortRows(ctx context.Context, cohort []annotationCohortItem) ([]annotationRow, error) {
	results, errs := cliutil.FanoutRun(ctx, cohort,
		func(ci annotationCohortItem) string { return ci.Key },
		func(fctx context.Context, ci annotationCohortItem) ([]annotationRow, error) {
			return r.itemRows(fctx, ci)
		})
	if len(errs) > 0 {
		return nil, classifyAPIError(errs[0].Err, r.flags)
	}
	seen := make(map[string]bool)
	rows := make([]annotationRow, 0)
	for _, res := range results {
		for _, row := range res.Value {
			if key := row.Summary.Key; key != "" {
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// childAnnotations returns every annotation of item. Zotero attaches an
// annotation to the attachment (the PDF), not to the item, so for anything but
// an attachment this lists the children and then reads the annotations of each
// attachment. The desktop API returns an attachment's annotations only with
// itemType=annotation.
func (r *annotationReader) childAnnotations(ctx context.Context, key string, item map[string]any) ([]map[string]any, error) {
	attachments := []map[string]any{item}
	direct := zoteroString(item, "itemType") == "attachment"
	if !direct {
		// Page through the children: an item with many attachments spans pages.
		children, err := r.fetchAll(ctx, "/items/"+url.PathEscape(key)+"/children", nil, 0)
		if err != nil {
			return nil, err
		}
		attachments = children
	}
	annotations := []map[string]any{}
	for _, attachment := range attachments {
		// If a parent disappears after the first read, the desktop can
		// answer /children with the whole library, including standalone PDFs.
		if !direct && zoteroString(attachment, "parentItem") != key {
			continue
		}
		attachmentKey := zoteroString(attachment, "key")
		if zoteroString(attachment, "itemType") != "attachment" || attachmentKey == "" || !annotatableAttachment(attachment) {
			continue
		}
		// Page through the annotations: Zotero returns one page at a time.
		items, err := r.fetchAll(ctx, "/items/"+url.PathEscape(attachmentKey)+"/children", map[string]string{"itemType": "annotation"}, 0)
		if err != nil {
			return nil, err
		}
		for _, annotation := range items {
			if zoteroString(annotation, "itemType") == "annotation" && zoteroString(annotation, "parentItem") == attachmentKey {
				annotations = append(annotations, annotation)
			}
		}
	}
	return annotations, nil
}

// annotatableAttachment reports whether an attachment can hold annotations: a
// stored PDF, EPUB or web snapshot. The Web API answers 400 to /children of any
// other, which would fail the whole read.
func annotatableAttachment(attachment map[string]any) bool {
	if zoteroString(attachment, "linkMode") == "linked_url" {
		return false
	}
	switch zoteroString(attachment, "contentType") {
	case "application/pdf", "application/epub+zip", "text/html":
		return true
	}
	return false
}

// itemRows returns the annotations of one top-level item.
func (r *annotationReader) itemRows(ctx context.Context, ci annotationCohortItem) ([]annotationRow, error) {
	item := ci.Item
	if item == nil {
		data, err := r.get(ctx, "items", "/items/"+url.PathEscape(ci.Key), nil)
		if err != nil {
			return nil, err
		}
		if item, err = decodeZoteroItem(data); err != nil {
			return nil, err
		}
	}
	// A tag filter can return children even on /items/top. A child PDF
	// never owns its annotations, even when named by an item: arm.
	if zoteroString(item, "parentItem") != "" {
		return nil, nil
	}
	// The live child count spares a request for a childless item. The mirror's
	// copy is stale until the item itself changes, and Zotero counts children
	// only for regular items, so neither case is gated.
	if r.current().dataSource != "local" && zoteroString(item, "itemType") != "attachment" && !zoteroItemHasChildren(item) {
		return nil, nil
	}
	annotations, err := r.childAnnotations(ctx, ci.Key, item)
	if err != nil {
		return nil, err
	}
	summaries := annotationSummariesFromItems(annotations)
	title := zoteroItemTitle(item)
	rows := make([]annotationRow, 0, len(summaries))
	for _, summary := range summaries {
		summary.ItemKey = ci.Key
		summary.ItemTitle = title
		rows = append(rows, annotationRow{Summary: summary, Owner: item})
	}
	return rows, nil
}

// attachOwners finds the top-level item behind each annotation's attachment
// and records it on the row. An attachment with no parent is its own owner.
// A deleted attachment or parent leaves the row without an owner.
func (r *annotationReader) attachOwners(ctx context.Context, rows []annotationRow) ([]annotationRow, error) {
	seen := make(map[string]bool)
	var attachmentKeys []string
	for _, row := range rows {
		if key := row.Summary.ParentItem; key != "" && !seen[key] {
			seen[key] = true
			attachmentKeys = append(attachmentKeys, key)
		}
	}
	attachments, err := r.itemsByKey(ctx, "/items", map[string]string{"itemType": "attachment"}, attachmentKeys)
	if err != nil {
		return nil, classifyAPIError(err, r.flags)
	}
	var parentKeys []string
	for _, key := range attachmentKeys {
		if parent := zoteroString(attachments[key], "parentItem"); parent != "" && !seen[parent] {
			seen[parent] = true
			parentKeys = append(parentKeys, parent)
		}
	}
	parents, err := r.itemsByKey(ctx, "/items/top", nil, parentKeys)
	if err != nil {
		return nil, classifyAPIError(err, r.flags)
	}
	for i := range rows {
		ownerKey := rows[i].Summary.ParentItem
		owner := attachments[ownerKey]
		if parent := zoteroString(owner, "parentItem"); parent != "" {
			owner, ownerKey = parents[parent], parent
		}
		if owner == nil {
			continue
		}
		rows[i].Owner = owner
		rows[i].Summary.ItemKey = ownerKey
		rows[i].Summary.ItemTitle = zoteroItemTitle(owner)
	}
	return rows, nil
}

// annotationKeyChunk is how many keys go into one itemKey request; the Zotero
// API caps itemKey at 50 keys.
const annotationKeyChunk = 50

// itemsByKey reads items by key; a key that names no item is absent from the
// result. The API takes the keys in itemKey batches on the list path, narrowed
// by params, and includes trashed items: the Web API still lists the
// annotations of a trashed paper. The mirror's item list does not take itemKey,
// so the mirror is read one key at a time.
func (r *annotationReader) itemsByKey(ctx context.Context, path string, params map[string]string, keys []string) (map[string]map[string]any, error) {
	items := make(map[string]map[string]any, len(keys))
	if r.current().dataSource == "local" {
		for _, key := range keys {
			data, err := r.get(ctx, "items", "/items/"+url.PathEscape(key), nil)
			if annotationOwnerMissing(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if items[key], err = decodeZoteroItem(data); err != nil {
				return nil, err
			}
		}
		return items, nil
	}
	for chunk := range slices.Chunk(keys, annotationKeyChunk) {
		query := map[string]string{"itemKey": strings.Join(chunk, ","), "includeTrashed": "1"}
		maps.Copy(query, params)
		rows, err := r.fetchAll(ctx, path, query, 0)
		if err != nil {
			return nil, err
		}
		for _, item := range rows {
			items[zoteroString(item, "key")] = item
		}
	}
	return items, nil
}

// annotationOwnerMissing reports that an owner lookup found nothing: an API 404,
// or the local mirror's not-found error.
func annotationOwnerMissing(err error) bool {
	return err != nil && (apiStatus(err) == 404 || ExitCode(err) == 3)
}

// resolveCohort maps a scope expression to the top-level items it names.
// restricted is false for the whole library. collection, tag, and item arms
// read through the shared source rule; query and saved-search arms need the
// local mirror, as they do in the other scope adopters.
func (r *annotationReader) resolveCohort(ctx context.Context, expr string) ([]annotationCohortItem, bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, false, nil
	}
	spec, err := parseScopeSpec(expr)
	if err != nil {
		return nil, false, err
	}
	if err := validateScopeKeys(spec); err != nil {
		return nil, false, err
	}
	if spec.Type == "library" {
		return nil, false, nil
	}
	arms := []scopeSpec{spec}
	if spec.Type == scopeTypeIntersection {
		arms = spec.Arms
	}
	var cohort []annotationCohortItem
	for i, arm := range arms {
		items, err := r.armItems(ctx, arm)
		if err != nil {
			return nil, false, err
		}
		if i == 0 {
			cohort = items
			continue
		}
		cohort = intersectAnnotationCohorts(cohort, items)
	}
	if cohort == nil {
		cohort = []annotationCohortItem{}
	}
	return cohort, true, nil
}

func intersectAnnotationCohorts(a, b []annotationCohortItem) []annotationCohortItem {
	inB := make(map[string]annotationCohortItem, len(b))
	for _, item := range b {
		inB[item.Key] = item
	}
	out := make([]annotationCohortItem, 0, len(a))
	for _, item := range a {
		other, ok := inB[item.Key]
		if !ok {
			continue
		}
		if item.Item == nil {
			item.Item = other.Item
		}
		out = append(out, item)
	}
	return out
}

func (r *annotationReader) armItems(ctx context.Context, arm scopeSpec) ([]annotationCohortItem, error) {
	switch arm.Type {
	case "item":
		data, err := r.get(ctx, "items", "/items/"+url.PathEscape(arm.Value), nil)
		if err != nil {
			if apiStatus(err) == 404 {
				return nil, notFoundErr(fmt.Errorf("item %s not found", arm.Value))
			}
			return nil, classifyAPIError(err, r.flags)
		}
		item, err := decodeZoteroItem(data)
		if err != nil {
			return nil, err
		}
		return []annotationCohortItem{{Key: arm.Value, Item: item}}, nil
	case "collection":
		escaped := url.PathEscape(arm.Value)
		if _, err := r.get(ctx, "collections", "/collections/"+escaped, nil); err != nil {
			if apiStatus(err) == 404 {
				return nil, notFoundErr(fmt.Errorf("collection %s not found", arm.Value))
			}
			return nil, classifyAPIError(err, r.flags)
		}
		return r.listCohort(ctx, "/collections/"+escaped+"/items/top", nil)
	case "tag":
		tag, err := tagFilterQuery(arm.Value)
		if err != nil {
			return nil, err
		}
		return r.listCohort(ctx, "/items/top", map[string]string{"tag": tag})
	default:
		return r.mirrorCohort(ctx, arm)
	}
}

func (r *annotationReader) listCohort(ctx context.Context, path string, params map[string]string) ([]annotationCohortItem, error) {
	items, err := r.fetchAll(ctx, path, params, 0)
	if err != nil {
		return nil, classifyAPIError(err, r.flags)
	}
	out := make([]annotationCohortItem, 0, len(items))
	for _, item := range items {
		if key := zoteroString(item, "key"); key != "" {
			out = append(out, annotationCohortItem{Key: key, Item: item})
		}
	}
	return out, nil
}

func (r *annotationReader) mirrorCohort(ctx context.Context, arm scopeSpec) ([]annotationCohortItem, error) {
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return nil, fmt.Errorf("opening local database: %w", err)
	}
	if db == nil {
		return nil, errUnsyncedStoreFor(r.cmd, r.flags)
	}
	defer db.Close()
	if arm.Type == "query" {
		if err := requireAnnotationMirror(ctx, db, r.flags); err != nil {
			return nil, err
		}
	}
	result, err := resolveAnnotationScopeArm(ctx, r.current(), db, arm)
	if err != nil {
		return nil, err
	}
	if result.Precondition != "" {
		return nil, scopePreconditionErr(ctx, r.cmd.OutOrStdout(), r.flags, commandRegistryPath(r.cmd), result)
	}
	out := make([]annotationCohortItem, 0, len(result.Keys))
	for _, key := range result.Keys {
		out = append(out, annotationCohortItem{Key: key})
	}
	return out, nil
}

// A single cached item does not make the annotation index or a query
// cohort complete. Apply the same checkpoint rule as a local /items list.
func requireAnnotationMirror(ctx context.Context, db *store.Store, flags *rootFlags) error {
	unfinished, err := requireLocalListSynced(ctx, db, "/items")
	noteIncompleteMirror(flags, DataProvenance{unfinishedPass: unfinished}, err)
	return err
}

// resolveAnnotationScopeArm resolves one scope arm on the mirror to the
// top-level items whose annotations it selects.
func resolveAnnotationScopeArm(ctx context.Context, flags *rootFlags, db *store.Store, arm scopeSpec) (scopeResult, error) {
	result, err := resolveScopeLive(ctx, flags, localQueryStore{Store: db}, arm)
	if err == nil && arm.Type == "query" {
		result.Keys, err = topLevelItemKeys(ctx, db, result.Keys)
	}
	return result, err
}

// topLevelItemKeys turns the keys of a full-text match into top-level item
// keys: a child hit counts for the item that owns it, and a key that the mirror
// no longer holds is dropped.
func topLevelItemKeys(ctx context.Context, db *store.Store, keys []string) ([]string, error) {
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		// Zotero nests at most item, attachment, annotation.
		for range 3 {
			raw, err := db.GetContext(ctx, "items", key)
			if errors.Is(err, store.ErrNotFound) {
				key = ""
				break
			}
			if err != nil {
				return nil, fmt.Errorf("reading local item %s: %w", key, err)
			}
			item, err := decodeZoteroItem(raw)
			if err != nil {
				return nil, err
			}
			parent := zoteroString(item, "parentItem")
			if parent == "" {
				break
			}
			key = parent
		}
		if key != "" && !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out, nil
}

// noteEmptyLocalAnnotations tells the caller that an empty answer came from
// the local mirror, which may lag the library.
func noteEmptyLocalAnnotations(cmd *cobra.Command, prov DataProvenance, count int) {
	if count > 0 || prov.Source != "local" || commandQuiet(cmd) {
		return
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "note: no annotations matched in the local mirror; it can lag the library. Run '"+syncCommandFor("zotio sync")+"', or use --refresh")
}
