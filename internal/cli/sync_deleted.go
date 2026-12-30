// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"zotio/internal/client"
	"zotio/internal/store"
)

// Upstream deletions on the Web API plane.
//
// An incremental pass asks for objects changed since its checkpoint, and an
// object another client deleted is not a changed object: it is simply absent.
// Without more evidence its mirror row survived every incremental sync until a
// `sync --full` swept it. The Web API publishes that evidence directly:
// `GET /deleted?since=<version>` lists the keys of every collection, saved
// search and item permanently deleted after the version, and its
// Last-Modified-Version header names the library version the list covers.
//
// The checkpoint of a pass is what lets the next sync skip the window, so it
// may advance only together with the deletions that window owes. On the Web
// plane the passes of the deletion-feed resources therefore leave their
// completion stamp to this step: one feed read per run, from the lowest
// stored checkpoint among them, after every pass ran, so the feed covers at
// least the versions the passes read. The reaps and the stamps then commit in
// one store transaction. A feed that fails or cannot be trusted commits
// neither: the cursors stay, and the next sync rereads the window.
//
// The feed lists keys deleted at some point in the window, not keys absent
// now: a snapshot restore re-creates objects under their archived keys. So a
// listed key the mirror holds is reaped only after a keyed read of the same
// library, at or above the feed's version, does not return it.
//
// The desktop plane implements no /deleted route (ADR-0007). It is identified
// by isLocalZoteroAPI, the predicate the tag snapshot uses, never by a 404:
// a 404 from the Web API is a failure like any other.

// syncDeletionDeferralContextKey marks a run whose deletion-feed passes leave
// their completion stamp to applyUpstreamDeletions.
type syncDeletionDeferralContextKey struct{}

// syncDeferredCheckpoint is the completion stamp a pass left to the deletion
// step: the stored checkpoint it started from, the library version it read at,
// the row count and the duration of the pass.
type syncDeferredCheckpoint struct {
	Since    int
	Version  int
	Count    int
	Duration time.Duration
}

// deletionFeedResource reports whether the deletion feed covers a sync
// resource. Tags keep their own snapshot evidence.
func deletionFeedResource(resource string) bool {
	switch canonicalStoreResource(resource) {
	case "items", "items-trash", "collections", "searches":
		return true
	}
	return false
}

// syncDefersCheckpoint reports whether a pass of resource must leave its
// completion stamp to the run's deletion step. Only an incremental pass that
// starts from a stored checkpoint has a window the feed must cover; a first
// pass is unfiltered and a full pass sweeps.
func syncDefersCheckpoint(ctx context.Context, resource string, full bool, storedVersion int) bool {
	if full || storedVersion <= 0 || !deletionFeedResource(resource) {
		return false
	}
	on, _ := ctx.Value(syncDeletionDeferralContextKey{}).(bool)
	return on
}

// syncReapTallyContextKey carries the run's per-resource reap counts.
type syncReapTallyContextKey struct{}

// syncReapTally counts the rows a run reaped per store resource, across the
// concurrent workers and the post-pass steps.
type syncReapTally struct {
	mu     sync.Mutex
	counts map[string]int
}

func syncReapTallyFrom(ctx context.Context) *syncReapTally {
	tally, _ := ctx.Value(syncReapTallyContextKey{}).(*syncReapTally)
	return tally
}

// recordSyncReaped adds n reaped rows of resource to the run's tally and
// emits a sync_reaped event naming the evidence (source).
func recordSyncReaped(ctx context.Context, resource, source string, n int) {
	if n <= 0 {
		return
	}
	if tally := syncReapTallyFrom(ctx); tally != nil {
		tally.mu.Lock()
		if tally.counts == nil {
			tally.counts = map[string]int{}
		}
		tally.counts[resource] += n
		tally.mu.Unlock()
	}
	if !humanFriendly {
		emitSyncEvent(ctx, struct {
			Event    string `json:"event"`
			Resource string `json:"resource"`
			Count    int    `json:"count"`
			Source   string `json:"source"`
		}{"sync_reaped", resource, n, source})
	}
}

// snapshot returns a copy of the counts; never nil.
func (t *syncReapTally) snapshot() map[string]int {
	out := map[string]int{}
	if t == nil {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.counts {
		out[k] = v
	}
	return out
}

// syncFullObservationContextKey carries the complete key listings a --full
// run's item sweeps verified, for dropping pending writes of keys in neither.
type syncFullObservationContextKey struct{}

// syncFullObservation holds the verified complete key set per item resource.
type syncFullObservation struct {
	mu   sync.Mutex
	seen map[string]map[string]bool
	// heldCollections are absent from the complete collection listing, but
	// mirrored items named them when that pass ended.
	heldCollections []string
}

// holdCollectionsWithMembers adds the mirrored collections that listed lacks to
// it if mirrored items still name them. The items pass of the same --full run
// refreshes those items; until it has, the row is what makes a later sync repair
// them. reapHeldCollections then removes the rows.
func holdCollectionsWithMembers(ctx context.Context, db *store.Store, listed map[string]bool) error {
	obs, _ := ctx.Value(syncFullObservationContextKey{}).(*syncFullObservation)
	if obs == nil {
		return nil
	}
	mirrored, err := db.ResourceIDs("collections")
	if err != nil {
		return err
	}
	var absent []string
	for key := range mirrored {
		if !listed[key] {
			absent = append(absent, key)
		}
	}
	// Inspect the items once, not once per absent collection.
	referenced, err := db.ReferencedCollectionKeys(ctx, absent)
	if err != nil {
		return err
	}
	held := make([]string, 0, len(referenced))
	for key := range referenced {
		held = append(held, key)
		listed[key] = true
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	obs.heldCollections = held
	return nil
}

// reapHeldCollections removes the held collections once every item was read,
// and reports whether it left work to a later sync. A collection that items
// still name is probed first: a live member that names it shows the desktop's
// trash, which the listing leaves out. Otherwise it was erased after the items
// were read, or that is unproven, and its row is what makes the next sync probe
// it and repair the members.
func reapHeldCollections(ctx context.Context, c syncHTTPClient, db *store.Store, held []string, itemsListed bool) (incomplete bool, err error) {
	var out incrementalReapOutcome
	if !itemsListed {
		out.warn(ctx, "items", "a deleted collection was kept because items did not sync completely, so member links still name it; run `"+syncCommandFor("zotio sync")+"` (which includes items) to repair them and drop it")
		return true, nil
	}
	_, _, probes := classifyAbsentCollections(ctx, c, db, held, &out)
	if err := syncLibraryGuardFrom(ctx).refused(); err != nil {
		return true, err
	}
	if probes.members == nil {
		return true, nil
	}
	reaped := 0
	for _, key := range held {
		if err = ctx.Err(); err != nil {
			break
		}
		if len(probes.members[key]) > 0 && !probes.named[key] {
			continue
		}
		if err = db.ReapResource("collections", key); err != nil {
			err = fmt.Errorf("collections: reaping deleted rows: %w", err)
			break
		}
		reaped++
	}
	syncChangeTrackerFrom(ctx).addDeleted("collections", reaped)
	recordSyncReaped(ctx, "collections", "full_pass", reaped)
	return out.incomplete || err != nil, err
}

// syncObservesBothItemStates reports whether the run settles pending writes
// itself, once it has both item listings (dropUnlistedPendingWrites). Until
// then a key one listing lacks may only have moved to or from the trash.
func syncObservesBothItemStates(ctx context.Context) bool {
	obs, _ := ctx.Value(syncFullObservationContextKey{}).(*syncFullObservation)
	return obs != nil
}

// recordSyncFullObservation keeps the key set of a swept item listing. Only
// a pass whose sweep ran (complete, unfiltered, count- and order-verified)
// calls it.
func recordSyncFullObservation(ctx context.Context, resource string, keys map[string]bool) {
	obs, _ := ctx.Value(syncFullObservationContextKey{}).(*syncFullObservation)
	if obs == nil || (resource != "items" && resource != "items-trash") {
		return
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if obs.seen == nil {
		obs.seen = map[string]map[string]bool{}
	}
	obs.seen[resource] = keys
}

// union returns the keys of both complete item listings, or false when
// either listing is missing: absence from one of them proves nothing.
func (obs *syncFullObservation) union() (map[string]bool, bool) {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	live, okLive := obs.seen["items"]
	trash, okTrash := obs.seen["items-trash"]
	if !okLive || !okTrash {
		return nil, false
	}
	all := make(map[string]bool, len(live)+len(trash))
	for k := range live {
		all[k] = true
	}
	for k := range trash {
		all[k] = true
	}
	return all, true
}

// dropUnlistedPendingWrites drops create and update markers of item keys that
// neither complete listing of the run names and a read by key cannot find: the
// object is gone, typically deleted before any deletion-feed window this mirror
// can read. It reports them like the feed's deleted_upstream keys. settled is
// false when a listing is missing, so nothing was decided.
func dropUnlistedPendingWrites(ctx context.Context, c syncHTTPClient, db *store.Store, obs *syncFullObservation) (dropped []store.UpstreamDeletedWrite, settled bool, err error) {
	seen, ok := obs.union()
	if !ok {
		return nil, false, nil
	}
	var deletions []string
	absent := make(map[string]bool)
	desktop := isLocalZoteroAPI(c.Plane())
	for _, resource := range []string{"items", "items-trash"} {
		pending, err := db.PendingWritesContext(ctx, resource)
		if err != nil {
			return nil, false, err
		}
		for key, mark := range pending {
			if seen[key] {
				continue
			}
			if mark.Deleted && resource == "items-trash" {
				continue // check the pair once
			}
			if mark.Deleted && !desktop {
				deletions = append(deletions, key)
				continue
			}
			// Moves between the listings can hide a key. On the desktop
			// even two key listings at the same version can miss a move:
			// local changes need not advance the library version.
			found, err := readOneByKey(ctx, c, "/items", key)
			if err != nil {
				return nil, false, err
			}
			if found == nil {
				absent[key] = mark.Deleted
			}
		}
	}
	// The Web API includes trashed items in a single keyed listing.
	if len(deletions) > 0 {
		sort.Strings(deletions)
		present, err := readByKey(ctx, c, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, deletions, 0)
		if err != nil {
			return nil, false, err
		}
		for _, key := range deletions {
			if _, found := present[key]; !found {
				absent[key] = true
			}
		}
	}
	dropped, err = db.DropPendingWritesAbsentFromContext(ctx, absent)
	if err != nil {
		return nil, false, err
	}
	reportDeletedUpstream(ctx, dropped, "a complete listing no longer has it; dropped the local write zotio had not seen confirmed")
	return dropped, true, nil
}

// reportDeletedUpstream emits one deleted_upstream warning per dropped write.
func reportDeletedUpstream(ctx context.Context, writes []store.UpstreamDeletedWrite, detail string) {
	for _, d := range writes {
		message := fmt.Sprintf("%s/%s was deleted upstream; %s", d.Resource, d.Key, detail)
		if humanFriendly {
			fmt.Fprintf(os.Stderr, "warning: %s\n", message)
			continue
		}
		emitSyncEvent(ctx, struct {
			Event    string `json:"event"`
			Resource string `json:"resource"`
			Key      string `json:"key"`
			Reason   string `json:"reason"`
			Message  string `json:"message"`
		}{"sync_warning", d.Resource, d.Key, "deleted_upstream", message})
	}
}

// upstreamDeletionOutcome is what the deletion step did. err non-nil means no
// checkpoint in held advanced and no row was reaped; committed lists the
// resources whose checkpoints advanced.
type upstreamDeletionOutcome struct {
	deletedUpstream []store.UpstreamDeletedWrite
	held            []string
	committed       []string
	err             error
}

// deletionFeed is the decoded body of GET /deleted.
type deletionFeed struct {
	Collections []string
	Searches    []string
	Items       []string
}

// parseDeletionFeed accepts only a JSON object whose collections, searches
// and items buckets are all present and arrays of Zotero keys. A missing,
// null or non-array bucket is not the feed: reading it as empty would advance
// the checkpoints past deletions never listed.
func parseDeletionFeed(data json.RawMessage) (deletionFeed, error) {
	var buckets map[string]json.RawMessage
	if err := json.Unmarshal(data, &buckets); err != nil || buckets == nil {
		return deletionFeed{}, errors.New("the response is not a deletion feed object")
	}
	var feed deletionFeed
	for _, bucket := range []struct {
		name string
		dst  *[]string
	}{{"collections", &feed.Collections}, {"searches", &feed.Searches}, {"items", &feed.Items}} {
		raw, ok := buckets[bucket.name]
		if trimmed := bytes.TrimSpace(raw); !ok || len(trimmed) == 0 || trimmed[0] != '[' {
			return deletionFeed{}, fmt.Errorf("the %s bucket is missing or not a list", bucket.name)
		}
		if err := json.Unmarshal(raw, bucket.dst); err != nil {
			return deletionFeed{}, fmt.Errorf("the %s bucket is not a list of keys", bucket.name)
		}
		for _, key := range *bucket.dst {
			if validateKeyArg(bucket.name, key) != nil {
				return deletionFeed{}, fmt.Errorf("the %s bucket holds an invalid key %q", bucket.name, key)
			}
		}
	}
	return feed, nil
}

// feedLibraryPattern finds the library segment of a Web API base URL.
var feedLibraryPattern = regexp.MustCompile(`/(users|groups)/([0-9]+)(?:/|$)`)

// feedLibrary is the library a Web API base URL addresses, as object JSON
// names it. users/0 is the desktop alias, not a library identity.
func feedLibrary(base string) store.LibraryRef {
	parsed, err := url.Parse(base)
	if err != nil {
		return store.LibraryRef{}
	}
	m := feedLibraryPattern.FindStringSubmatch(parsed.Path)
	if m == nil || m[2] == "0" {
		return store.LibraryRef{}
	}
	libType := "user"
	if m[1] == "groups" {
		libType = "group"
	}
	return store.LibraryRef{Type: libType, ID: m[2]}
}

// keyedReadBatchSize is the Web API's limit on keys per keyed listing.
const keyedReadBatchSize = 50

// confirmAbsent returns the keys a keyed read of the library does not return:
// the only feed keys that are gone now. Each response must report a library
// version at or above the feed's, so it describes the state the feed does.
func confirmAbsent(ctx context.Context, c syncHTTPClient, path, keyParam string, extra map[string]string, keys []string, feedVersion int) ([]string, error) {
	present, err := readByKey(ctx, c, path, keyParam, extra, keys, feedVersion)
	if err != nil {
		return nil, err
	}
	absent := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, ok := present[k]; !ok {
			absent = append(absent, k)
		}
	}
	return absent, nil
}

// readByKey returns the requested objects the library holds, by key. A key
// missing from the result is not in the library; any error means nothing is
// known. Every list response must report a library version at or above
// minVersion.
//
// The desktop's keyed listing cannot show absence. itemKey leaves out trashed
// items and what hangs below them, includeTrashed or not, and adds the children
// of the requested items; collectionKey and searchKey are ignored, so the whole
// list comes back, cut to any limit. There the listing is only a batched way to
// find objects, and a key it does not return is read on its own, where absence
// is a 404.
func readByKey(ctx context.Context, c syncHTTPClient, path, keyParam string, extra map[string]string, keys []string, minVersion int) (map[string]json.RawMessage, error) {
	return (&keyReader{c: c}).read(ctx, path, keyParam, extra, keys, minVersion)
}

// keyReader is readByKey for a step that reads in batches: on the desktop the
// batches at the same version share one pair of item key listings.
type keyReader struct {
	c              syncHTTPClient
	listed         map[string]bool // every item the desktop holds; nil if unproven
	listingRead    bool
	listingVersion int
}

// itemKeys returns every item key of the desktop library, or nil. The live and
// trash listings together name every item, the children of trashed items
// included (in the trash listing), so a key in neither is absent. That holds
// only for two verified listings of one library version. A later batch
// can see a newer version or a restored library with a lower version.
func (r *keyReader) itemKeys(ctx context.Context, currentVersion int) map[string]bool {
	if r.listingRead {
		if currentVersion == 0 {
			return nil
		}
		if r.listingVersion == currentVersion {
			return r.listed
		}
	}
	// Attempt the pair once per observed version, even if verification fails.
	r.listingRead, r.listingVersion, r.listed = true, currentVersion, nil
	c, ok := r.c.(syncVersionHeaderHTTPClient)
	if !ok {
		return nil
	}
	listed := map[string]bool{}
	version := 0
	for _, path := range []string{"/items", "/items/trash"} {
		data, at, total, err := c.GetWithVersionAndHeaderContext(ctx, path, map[string]string{"format": "keys"}, "Total-Results")
		if err != nil || at <= 0 || currentVersion != 0 && at != currentVersion || version != 0 && at != version {
			return nil
		}
		version = at
		keys, err := verifiedKeySet(data, total)
		if err != nil {
			return nil
		}
		for key := range keys {
			listed[key] = true
		}
	}
	r.listed = listed
	r.listingVersion = version
	return listed
}

func (r *keyReader) read(ctx context.Context, path, keyParam string, extra map[string]string, keys []string, minVersion int) (map[string]json.RawMessage, error) {
	c := r.c
	desktop := isLocalZoteroAPI(c.Plane())
	present := map[string]json.RawMessage{}
	var missing []string
	var latestVersion int
	for start := 0; start < len(keys); start += keyedReadBatchSize {
		chunk := keys[start:min(start+keyedReadBatchSize, len(keys))]
		requested := make(map[string]bool, len(chunk))
		for _, k := range chunk {
			requested[k] = true
		}
		params := map[string]string{keyParam: strings.Join(chunk, ",")}
		if !desktop {
			params["limit"] = strconv.Itoa(keyedReadBatchSize)
		}
		for k, v := range extra {
			params[k] = v
		}
		var data json.RawMessage
		var version int
		var totalHeader string
		var err error
		if headers, ok := c.(syncVersionHeaderHTTPClient); ok && !desktop {
			data, version, totalHeader, err = headers.GetWithVersionAndHeaderContext(ctx, path, params, "Total-Results")
		} else {
			data, version, err = c.GetWithVersionContext(ctx, path, params)
		}
		if err != nil {
			return nil, fmt.Errorf("GET %s?%s=…: %w", path, keyParam, err)
		}
		if version < minVersion {
			return nil, fmt.Errorf("GET %s?%s=… reported library version %d, below the feed's %d", path, keyParam, version, minVersion)
		}
		rows, err := decodeListPage[json.RawMessage](data, "keyed read")
		if err != nil {
			return nil, err
		}
		if err := syncLibraryGuardFrom(ctx).check(rows); err != nil {
			return nil, err
		}
		if !desktop {
			// The batch fits one page. A short JSON array alone cannot
			// prove that any missing keys are gone.
			total, known, err := parseTotalResults(totalHeader)
			if err != nil {
				return nil, err
			}
			if known && total != len(rows) {
				return nil, fmt.Errorf("GET %s?%s=… reported Total-Results %d but sent %d objects", path, keyParam, total, len(rows))
			}
			if !known && len(rows) < len(requested) {
				return nil, fmt.Errorf("GET %s?%s=… omitted requested keys without Total-Results", path, keyParam)
			}
		}
		for _, raw := range rows {
			var obj struct {
				Key string `json:"key"`
			}
			if json.Unmarshal(raw, &obj) != nil || obj.Key == "" {
				return nil, fmt.Errorf("GET %s?%s=… returned an object without a key", path, keyParam)
			}
			if !requested[obj.Key] {
				if desktop {
					continue
				}
				return nil, fmt.Errorf("GET %s?%s=… returned object %q that was not requested", path, keyParam, obj.Key)
			}
			if !desktop {
				delete(requested, obj.Key) // a duplicate cannot account for another key
			}
			present[obj.Key] = raw
		}
		if !desktop {
			continue
		}
		latestVersion = version
		for _, k := range chunk {
			if _, ok := present[k]; !ok {
				missing = append(missing, k)
			}
		}
	}
	if len(missing) == 0 {
		return present, nil
	}
	var listed map[string]bool
	if keyParam == "itemKey" {
		listed = r.itemKeys(ctx, latestVersion)
	}
	for _, k := range missing {
		if listed != nil && !listed[k] {
			continue
		}
		raw, err := readOneByKey(ctx, c, path, k)
		if err != nil {
			return nil, err
		}
		if raw != nil {
			present[k] = raw
		}
	}
	return present, nil
}

// readOneByKey returns one object, or nil when the plane answers that it has
// none under this key.
func readOneByKey(ctx context.Context, c syncHTTPClient, path, key string) (json.RawMessage, error) {
	objectPath := path + "/" + url.PathEscape(key)
	data, _, err := c.GetWithVersionContext(ctx, objectPath, nil)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("GET %s: %w", objectPath, err)
	}
	var obj struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(data, &obj) != nil || obj.Key != key {
		return nil, fmt.Errorf("GET %s returned something other than that object", objectPath)
	}
	if err := syncLibraryGuardFrom(ctx).check([]json.RawMessage{data}); err != nil {
		return nil, err
	}
	return data, nil
}

// heldFeedKeys keeps the feed keys the mirror holds under resourceTypes, in
// feed order. A trash sweep may already have removed the last row while
// leaving a pending update under items. The feed must still settle it.
func heldFeedKeys(ctx context.Context, db *store.Store, resourceTypes []string, keys []string) ([]string, error) {
	held, err := db.HeldKeysContext(ctx, resourceTypes, keys)
	if err != nil {
		return nil, err
	}
	if len(held) < len(keys) {
		for _, resource := range resourceTypes {
			if itemLifecycleSibling(resource) == "" {
				continue
			}
			pending, err := db.PendingWritesContext(ctx, resource)
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				if mark, ok := pending[key]; ok && !mark.Deleted {
					held[key] = true
				}
			}
		}
	}
	out := make([]string, 0, len(held))
	seen := map[string]bool{}
	for _, k := range keys {
		if held[k] && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

// applyUpstreamDeletions reads the deletion feed once for the deferred
// checkpoints, confirms each listed key the mirror holds is absent now, then
// removes those objects and commits the checkpoints in one store transaction.
// Every failure keeps every checkpoint.
func applyUpstreamDeletions(ctx context.Context, c syncHTTPClient, db *store.Store, deferred map[string]syncDeferredCheckpoint) upstreamDeletionOutcome {
	var out upstreamDeletionOutcome
	if len(deferred) == 0 {
		return out
	}
	resources := make([]string, 0, len(deferred))
	since := 0
	for resource, cp := range deferred {
		resources = append(resources, resource)
		if since == 0 || cp.Since < since {
			since = cp.Since
		}
	}
	sort.Strings(resources)
	out.held = resources
	fail := func(err error) upstreamDeletionOutcome {
		out.err = err
		for _, resource := range resources {
			message := fmt.Sprintf("could not read upstream deletions: %v; kept the %s checkpoint so the next `zotio sync` rereads this window", err, resource)
			if humanFriendly {
				fmt.Fprintf(os.Stderr, "warning: %s\n", message)
				continue
			}
			emitSyncEvent(ctx, struct {
				Event    string `json:"event"`
				Resource string `json:"resource"`
				Reason   string `json:"reason"`
				Message  string `json:"message"`
			}{"sync_warning", resource, "deletions_unread", message})
		}
		return out
	}
	cancelled := func() (upstreamDeletionOutcome, bool) {
		if err := ctx.Err(); err != nil {
			out.err = err
			return out, true
		}
		return out, false
	}
	if o, done := cancelled(); done {
		return o
	}
	data, version, err := c.GetWithVersionContext(ctx, "/deleted", map[string]string{"since": strconv.Itoa(since)})
	if err != nil {
		if o, done := cancelled(); done {
			return o
		}
		return fail(fmt.Errorf("GET /deleted?since=%d: %w", since, err))
	}
	if version <= 0 {
		return fail(fmt.Errorf("GET /deleted?since=%d sent no Last-Modified-Version, so the window it covers is unknown", since))
	}
	if version < since {
		return fail(fmt.Errorf("GET /deleted?since=%d reported library version %d, below the version requested", since, version))
	}
	feed, err := parseDeletionFeed(data)
	if err != nil {
		return fail(fmt.Errorf("GET /deleted?since=%d: %w", since, err))
	}
	// A listed key can exist again (a snapshot restore re-creates objects
	// under their archived keys). Reap only what a keyed read of the same
	// library no longer returns.
	var del store.UpstreamDeletions
	for _, kind := range []struct {
		listed   []string
		held     []string
		path     string
		keyParam string
		extra    map[string]string
		dst      *[]string
	}{
		{feed.Items, []string{"items", "items-trash", "fulltext"}, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, &del.Items},
		{feed.Collections, []string{"collections"}, "/collections", "collectionKey", nil, &del.Collections},
		{feed.Searches, []string{"searches"}, "/searches", "searchKey", nil, &del.Searches},
	} {
		held, err := heldFeedKeys(ctx, db, kind.held, kind.listed)
		if err != nil {
			return fail(fmt.Errorf("reading mirrored keys the feed names: %w", err))
		}
		if len(held) == 0 {
			continue
		}
		absent, err := confirmAbsent(ctx, c, kind.path, kind.keyParam, kind.extra, held, version)
		if err != nil {
			if o, done := cancelled(); done {
				return o
			}
			return fail(fmt.Errorf("confirming deleted keys: %w", err))
		}
		*kind.dst = absent
	}
	// A deleted collection that mirrored items still name keeps its row: the
	// row is the only record that their links need a repair, which the
	// incremental collection reconciliation performs (sync_reap.go).
	keep, err := db.ReferencedCollectionKeys(ctx, del.Collections)
	if err != nil {
		return fail(fmt.Errorf("finding items that list deleted collections: %w", err))
	}
	checkpoints := make([]store.SyncCheckpoint, 0, len(resources))
	for _, resource := range resources {
		cp := deferred[resource]
		// The feed may describe an older snapshot than a listing read just
		// before it. Advancing past the feed would skip deletions it never
		// covered, so the checkpoint stops at the feed's version; the next
		// sync refetches the few objects changed in between.
		v := cp.Version
		if v > version {
			v = version
		}
		checkpoints = append(checkpoints, store.SyncCheckpoint{Resource: resource, Source: c.Plane(), Version: v, Count: cp.Count})
	}
	result, err := db.ApplyUpstreamDeletionsContext(ctx, del, keep, checkpoints, feedLibrary(c.Plane()))
	if err != nil {
		if o, done := cancelled(); done {
			return o
		}
		return fail(fmt.Errorf("applying upstream deletions: %w", err))
	}
	out.held = nil
	out.committed = resources
	reapedResources := make([]string, 0, len(result.Reaped))
	for resource := range result.Reaped {
		reapedResources = append(reapedResources, resource)
	}
	sort.Strings(reapedResources)
	for _, resource := range reapedResources {
		n := result.Reaped[resource]
		syncChangeTrackerFrom(ctx).addDeleted(resource, n)
		recordSyncReaped(ctx, resource, "deleted_feed", n)
		if n > 0 && humanFriendly {
			fmt.Fprintf(os.Stderr, "  reaped %d %s row(s) for objects deleted upstream\n", n, resource)
		}
	}
	if result.Foreign > 0 {
		message := fmt.Sprintf("this mirror holds rows of two libraries: kept %d row(s) of another library that the deletion feed of %s names; give each library its own --db", result.Foreign, c.Plane())
		if humanFriendly {
			fmt.Fprintf(os.Stderr, "warning: %s\n", message)
		} else {
			emitSyncEvent(ctx, struct {
				Event   string `json:"event"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			}{"sync_warning", "mixed_libraries", message})
		}
	}
	out.deletedUpstream = result.DeletedUpstream
	reportDeletedUpstream(ctx, result.DeletedUpstream, "dropped its row and the local write zotio had not seen confirmed")
	for _, resource := range resources {
		cp := deferred[resource]
		emitSyncComplete(ctx, resource, cp.Count, cp.Duration)
	}
	return out
}

// emitSyncComplete reports a resource whose pass and checkpoint have landed.
func emitSyncComplete(ctx context.Context, resource string, total int, duration time.Duration) {
	if humanFriendly {
		return
	}
	emitSyncEvent(ctx, struct {
		Event      string `json:"event"`
		Resource   string `json:"resource"`
		Total      int    `json:"total"`
		DurationMS int64  `json:"duration_ms"`
	}{"sync_complete", resource, total, duration.Milliseconds()})
}

// upstreamDeletionIncomplete renders held checkpoints as incomplete-resource
// details for the run's exit policy.
func upstreamDeletionIncomplete(out upstreamDeletionOutcome) []string {
	if out.err == nil {
		return nil
	}
	details := make([]string, 0, len(out.held))
	reason := strings.TrimSpace(out.err.Error())
	for _, resource := range out.held {
		details = append(details, fmt.Sprintf("%s: upstream deletions unread (%s)", resource, reason))
	}
	return details
}
