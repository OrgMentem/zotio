// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"

	"zotio/internal/store"
)

// trackSyncRun installs the change tracker of one sync run and records in the
// mirror which resources the run changed, so that watch --workflow-on-change
// sees the changes of a sync in another process. It must be called before the
// run writes a row; the caller defers finish.
//
// A run that dies before finish, or whose finish fails, stays in flight in the
// mirror and reads as a change: an extra workflow run, never a lost one.
func trackSyncRun(ctx context.Context, db *store.Store, resources []string) (context.Context, *syncChangeTracker, func(), error) {
	resources = syncChangeResources(resources)
	if err := db.BeginSyncChangesContext(ctx, resources); err != nil {
		return ctx, nil, nil, err
	}
	tracker := &syncChangeTracker{}
	finish := func() {
		// A cancelled run still committed rows.
		if err := db.FinishSyncChangesContext(context.WithoutCancel(ctx), resources, tracker.changedResources()); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not record which resources this sync changed: %v\n", err)
		}
	}
	return context.WithValue(ctx, syncChangeTrackerContextKey{}, tracker), tracker, finish, nil
}

// syncChangeResources names the store resources a sync of resources writes.
func syncChangeResources(resources []string) []string {
	canonical := make([]string, 0, len(resources))
	for _, resource := range resources {
		canonical = append(canonical, canonicalStoreResource(resource))
	}
	return normalizeSyncResources(canonical)
}

// readSyncChangeMarks reads the change marks of the default mirror. The caller
// holds the installation writer lock.
func readSyncChangeMarks(ctx context.Context) (map[string]string, error) {
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		return nil, err
	}
	db, err := store.OpenWithContext(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening local database: %w", err)
	}
	defer db.Close()
	return db.SyncChangeMarksContext(ctx)
}

// syncChangeMarksDiffer reports whether a sync changed one of resources
// between two readings of the marks.
func syncChangeMarksDiffer(before, after map[string]string, resources []string) bool {
	for _, resource := range resources {
		if before[resource] != after[resource] {
			return true
		}
	}
	return false
}

// syncRowChanged reports whether a write changed a row. A full pass, or a sync
// from another plane, first strips the stored object versions so that every
// row is accepted again. Getting only its version back is not a change.
func syncRowChanged(before, after syncRowImage) bool {
	if !before.known || !after.known {
		return true
	}
	if before == after {
		return false
	}
	if !before.present || !after.present {
		return true
	}
	old, oldVersioned, oldOK := unversionedSyncRow(before.data)
	if !oldOK || oldVersioned {
		return true
	}
	current, _, ok := unversionedSyncRow(after.data)
	return !ok || !reflect.DeepEqual(old, current)
}

// unversionedSyncRow decodes a row without the versions a full pass strips,
// and reports whether it held one.
func unversionedSyncRow(data string) (row map[string]any, versioned, ok bool) {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&row); err != nil || row == nil {
		return nil, false, false
	}
	_, versioned = row["version"]
	delete(row, "version")
	if inner, isObject := row["data"].(map[string]any); isObject {
		_, innerVersioned := inner["version"]
		versioned = versioned || innerVersioned
		delete(inner, "version")
	}
	return row, versioned, true
}
