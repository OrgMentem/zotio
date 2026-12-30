// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Tail and watch progress that earlier versions kept beside the personal
// mirror for a group that only the base URL named. It is never moved: a command
// that would lose it stops and says how to finish it.

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// refuseLegacyGroupTail stops a tail on the group's mirror while the personal
// one holds its unfinished progress for the same API source: events that still
// owe a workflow run, or a position the group's mirror does not have. Without
// them the first poll would skip deletions.
func refuseLegacyGroupTail(ctx context.Context, resource, source, dbPath, specPath string) error {
	group := activeGroupIDLocked()
	if group == "" {
		return nil
	}
	legacy, err := defaultDBPathFor("", "zotio")
	if err != nil || legacy == dbPath {
		return err
	}
	if specPath != "" {
		hook, err := newTailTriggerHook(legacy, specPath, nil)
		if err != nil {
			return err
		}
		pending := hook.pendingPath(resource, source)
		if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) {
			return preconditionErr(fmt.Errorf("tail %s of group %s delivered events that still owe a run of %s; an earlier version recorded them in %s. To finish it, run tail once more with --db %q --follow=false; to drop those events instead, delete that file", resource, group, specPath, pending, legacy))
		}
	}
	cursorKey := "tail:" + resource
	// A group's mirror that cannot be read does not prove that it has a position.
	if own, err := storedTailCursor(ctx, dbPath, cursorKey, source); err == nil && own > 0 {
		return nil
	}
	cursor, err := storedTailCursor(ctx, legacy, cursorKey, source)
	if err != nil {
		return preconditionErr(fmt.Errorf("tail %s: cannot tell whether an earlier version kept the position of group %s in %s (%w); to start from the current records, pass --db %q", resource, group, legacy, err, dbPath))
	}
	if cursor == 0 {
		return nil
	}
	return preconditionErr(fmt.Errorf("an earlier version kept the position of tail %s for group %s in the personal mirror %s; to continue from it, pass --db %q; to start again from the current records in the group's own mirror, pass --db %q once", resource, group, legacy, legacy, dbPath))
}

// storedTailCursor reads a tail position from a mirror of any schema version,
// without migrating it; the next poll does that. A mirror from before zotio
// recorded the source of a position has none that a poll would use.
func storedTailCursor(ctx context.Context, dbPath, key, source string) (int, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	db, err := store.OpenReadOnlyDiagnosticContext(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	cursor, err := db.GetLibraryVersion(key, source)
	if err != nil && (strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such column")) {
		return 0, nil
	}
	return cursor, err
}

// refuseLegacyGroupWatch stops watch --workflow-on-change on the group's mirror
// while the marker beside the personal one still owes a run of the workflow
// for the group. A marker names no library, only its run can. Without such
// proof the first cycle on the group's mirror stops when the base URL names
// the group, and a later one, which has its own marker, only warns.
func refuseLegacyGroupWatch(cmd *cobra.Command, flags *rootFlags, specPath, owedPath string) error {
	group := activeGroupIDLocked()
	if group == "" {
		return nil
	}
	legacy, err := watchWorkflowOwedPathFor("", specPath)
	if err != nil || legacy == owedPath {
		return err
	}
	owed, loadErr := loadWatchWorkflowOwed(legacy)
	if loadErr == nil && !owed.changed() && owed.RunID == "" {
		return nil
	}
	spec, err := filepath.Abs(specPath)
	if err != nil {
		return err
	}
	library := "groups/" + canonicalGroupID(group)
	run := renderFollowUpCommand(group, shellQuotePath, commandText("workflow run"), commandValue(spec), commandText("--yes"))
	if owed.RunID != "" {
		for _, path := range []string{workflowRunCompletionPath(specPath, owed.RunID), workflowRunCheckpointPath(specPath), workflowRunScopedCheckpointPath(specPath, group)} {
			checkpoint, err := readWorkflowRunCheckpoint(path)
			if errors.Is(err, os.ErrNotExist) || (err == nil && checkpoint.RunID != owed.RunID) {
				continue
			}
			if err != nil {
				return unreadableWorkflowRunCheckpointErr(path, err)
			}
			if checkpoint.Done || (checkpoint.Library != "" && checkpoint.Library != library) {
				return nil
			}
			if checkpoint.Library == library {
				return preconditionErr(fmt.Errorf("an earlier watch left run %s of %s unfinished for group %s (marker %s, checkpoint %s); finish it with '%s --resume', then start watch again", owed.RunID, spec, group, legacy, path, run))
			}
			break
		}
	}
	if !flags.baseURLNamesGroup(group) {
		return nil
	}
	notice := fmt.Sprintf("an earlier watch recorded in %s that changes still owe a run of %s, but not whether they are the changes of group %s or of the personal library. For the group, run '%s' and then delete that file; for the personal library, finish them with a watch of that library", legacy, spec, group, run)
	if _, err := os.Stat(owedPath); !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(cmd.ErrOrStderr(), "[watch] warning: %s\n", notice)
		return nil
	}
	return preconditionErr(fmt.Errorf("%s. Then start watch again", notice))
}
