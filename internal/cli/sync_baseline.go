// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"zotio/internal/store"
)

// A filtered first pass must not look like a complete mirror.
//
// `--since-version N` asks the plane only for objects changed after N. On a
// resource that has a completed baseline that is an incremental refresh; on
// one that never completed an unfiltered pass it stores the recent objects
// alone, and the completion stamp it then wrote made every mirror reader
// (offline reads, snapshot export, import planning, health) treat that
// fragment as the library. sync therefore refuses the flag for such a
// resource before any request or mirror write.
//
// --max-pages and --latest-only stay accepted on a first pass: they cap the
// walk without filtering it, and a capped first pass leaves its resume cursor
// without a completion stamp.

// refuseSinceVersionWithoutBaseline returns an exit-9 precondition naming
// every selected resource that has no completed pass on plane, when
// sinceVersion is positive. db may be nil for a mirror that does not exist.
func refuseSinceVersionWithoutBaseline(ctx context.Context, db *store.Store, plane string, resources []string, sinceVersion int) error {
	if sinceVersion <= 0 {
		return nil
	}
	var missing []string
	for _, resource := range resources {
		if _, dependent := dependentSchemaSyncResources[resource]; dependent {
			continue // per-item-type schema passes send no since filter
		}
		if resource == "tags" {
			// The tag pass answers an explicit threshold with the whole
			// listing (ADR 0010), never a filtered one.
			continue
		}
		if db == nil {
			missing = append(missing, resource)
			continue
		}
		ok, err := db.HasSyncBaselineContext(ctx, resource, plane)
		if err != nil {
			return fmt.Errorf("reading the sync checkpoint for %s: %w", resource, err)
		}
		if !ok {
			missing = append(missing, resource)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return preconditionErr(fmt.Errorf("--since-version %d needs a completed sync of %s from this API first: a filtered first pass would store only objects changed after version %d and look like a complete mirror. Run a plain `zotio sync` first, then retry",
		sinceVersion, strings.Join(missing, ", "), sinceVersion))
}

// checkSinceVersionBaseline refuses a positive --since-version for any
// selected resource without a baseline. It reads the mirror through a
// read-only handle, so it creates, migrates and writes nothing; a mirror that
// is absent or cannot be opened read-only holds no usable baseline.
func checkSinceVersionBaseline(ctx context.Context, dbPath, plane string, resources []string, sinceVersion int) error {
	if sinceVersion <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Stat(dbPath); err != nil {
		return refuseSinceVersionWithoutBaseline(ctx, nil, plane, resources, sinceVersion)
	}
	ro, err := store.OpenReadOnlyContext(ctx, dbPath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return refuseSinceVersionWithoutBaseline(ctx, nil, plane, resources, sinceVersion)
	}
	defer ro.Close()
	return refuseSinceVersionWithoutBaseline(ctx, ro, plane, resources, sinceVersion)
}
