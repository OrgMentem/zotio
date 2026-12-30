// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"zotio/internal/store"
)

// A desktop library can go back to a lower version: the user restores a
// backup, or moves to a Zotero that counts versions in another way. Mirrored
// rows then carry versions above every one the library lists, and an item can
// be in the other state (live or trash) than before.
//
// Each item pass can notice this alone, but its sibling need not: its
// checkpoint can lie below the restored version, it can be resuming a first
// pass, or it can be missing from the run. Its old rows would then win over the
// restored ones. So a run looks at every item checkpoint before it starts a
// pass, and reads both states whole. A record keeps the fact until one run has
// done that, since the passes that succeed replace the evidence.
//
// A desktop that sends no library version (Zotero 7 to 9 can omit it) leaves
// the check to each pass, which records what it finds for the next run. A
// library that has passed the old checkpoint again before the next sync looks
// like an ordinary newer one; only sync --full repairs that mirror.

// itemLibraryRestored reports whether the item rows of the mirror come from a
// newer state of the library than the desktop serves, and records it. The
// version of the record is the one the mirror had reached; 0 means nothing is
// owed.
func itemLibraryRestored(ctx context.Context, c syncHTTPClient, db *store.Store) (bool, error) {
	plane := c.Plane()
	if !isLocalZoteroAPI(plane) {
		return false, nil
	}
	owed, err := db.GetLibraryVersion(store.ItemsRestoredResource, plane)
	if err != nil {
		return false, fmt.Errorf("reading the restored-library record: %w", err)
	}
	if owed > 0 {
		return true, nil
	}
	stored := 0
	for _, resource := range []string{"items", "items-trash"} {
		version, err := db.GetLibraryVersion(resource, plane)
		if err != nil {
			return false, fmt.Errorf("reading library-version checkpoint for %s: %w", resource, err)
		}
		stored = max(stored, version)
		// An unfinished pass has stored rows up to the version it started at.
		_, scope, _, _, err := db.GetSyncResumeStateContext(ctx, resource)
		if err != nil {
			return false, fmt.Errorf("reading sync cursor for %s: %w", resource, err)
		}
		var pass syncCursorProvenance
		if json.Unmarshal([]byte(scope), &pass) == nil && pass.Plane == plane {
			stored = max(stored, pass.ListingVersion)
			if pass.Watermark != nil {
				stored = max(stored, *pass.Watermark)
			}
		}
	}
	if stored == 0 {
		return false, nil
	}
	// Every listing carries the version of the library; searches are the
	// cheapest one.
	served := 0
	for _, path := range []string{"/searches", "/items"} {
		if _, served, err = c.GetWithVersionContext(ctx, path, map[string]string{"limit": "1"}); err == nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err != nil || served <= 0 || served >= stored {
		return false, nil
	}
	if err := recordItemLibraryRestored(ctx, db, plane, stored); err != nil {
		return false, err
	}
	return true, nil
}

// recordItemLibraryRestored makes the next run read both item states whole. A
// pass calls it when the check before the run saw nothing, because the desktop
// sent no version or the restore is newer: that pass repairs its own state only.
func recordItemLibraryRestored(ctx context.Context, db *store.Store, plane string, stored int) error {
	if !isLocalZoteroAPI(plane) {
		return nil
	}
	if err := db.SaveLibraryVersionContext(ctx, store.ItemsRestoredResource, plane, stored); err != nil {
		return fmt.Errorf("recording a restored library: %w", err)
	}
	return nil
}

// forgetFulltextCheckpoint makes the next full-text pass read the whole index.
// It still skips every document that it holds at the listed version.
func forgetFulltextCheckpoint(ctx context.Context, db *store.Store, plane string) error {
	version, err := db.GetLibraryVersion("fulltext", plane)
	if err == nil && version > 0 {
		err = db.ResetLibraryVersionContext(ctx, "fulltext", plane, 0)
	}
	if err != nil {
		return fmt.Errorf("resetting the fulltext checkpoint of a restored library: %w", err)
	}
	return nil
}

// reportLibraryRestored names one resource that restarts from page zero.
func reportLibraryRestored(ctx context.Context, resource string) {
	if humanFriendly {
		fmt.Fprintf(os.Stderr, "warning: %s: the library went back to an older version; restarting a full pass\n", resource)
		return
	}
	emitSyncEvent(ctx, struct {
		Event    string `json:"event"`
		Resource string `json:"resource"`
		Reason   string `json:"reason"`
	}{"sync_anomaly", resource, "library_version_regressed"})
}
