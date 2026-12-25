// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `items enrich --batch`: field fills travel up to 50 per POST /items through
// the shared batchItemUpdater (ADR 0008). Only enrichActionPatch batches; PDF
// attachments, tags and provenance strips keep their per-item paths.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/mutation"
)

// enrichBatchFlagsErr refuses the flags a batch cannot honour. It runs before
// any lookup, so a preview cannot succeed for a flag set the apply refuses.
func enrichBatchFlagsErr(cmd *cobra.Command, flags *rootFlags) error {
	if flags.maxFailures > 0 {
		return usageErr(fmt.Errorf("--max-failures cannot be honoured with --batch: up to %d items travel in one request, so a failure cannot stop the items sent alongside it; drop one of the two flags", zoteroBatchWriteMax))
	}
	if cmd.Flags().Changed("continue-on-error") && !flags.continueOnError {
		return usageErr(fmt.Errorf("--continue-on-error=false cannot be honoured with --batch: up to %d items travel in one request, so the run cannot stop before the items already sent; drop one of the two flags", zoteroBatchWriteMax))
	}
	return nil
}

// enrichBatchOps rewires the field-fill ops (index-aligned with proposals) to
// one batchItemUpdater. One list read per 50 keys replaces the per-item
// write-plane GET; the body and its journal inverse come from the same
// enrichFieldPatchBody the per-item PATCH uses. It returns nil when no op
// batches. A key with a second field-fill op keeps the per-item path for that
// op: it runs after the chunk that carries the first, re-reads the item and
// so cannot lose the precondition to its own batch-mate.
func enrichBatchOps(c *client.Client, proposals []enrichProposal, ops []mutation.Op, flags *rootFlags) (*batchItemUpdater, error) {
	batched := make([]int, 0, len(proposals))
	keys := make([]string, 0, len(proposals))
	seen := make(map[string]bool, len(proposals))
	for i := range proposals {
		if proposals[i].Action != enrichActionPatch || seen[proposals[i].Key] {
			continue
		}
		seen[proposals[i].Key] = true
		batched = append(batched, i)
		keys = append(keys, proposals[i].Key)
	}
	if len(batched) == 0 {
		return nil, nil
	}
	if c == nil {
		return nil, errors.New("--batch needs the Zotero write client")
	}
	// A cached list would carry stale versions and turn every write into a 412.
	c.NoCache = true
	snapshots, err := fetchFoundItemSnapshots(c, keys, flags)
	if err != nil {
		return nil, err
	}
	objects := make([]map[string]any, 0, len(batched))
	slots := make(map[int]int, len(batched))
	for _, i := range batched {
		p := proposals[i]
		path := replacePathParam("/items/{itemKey}", "itemKey", p.Key)
		snapshot, ok := snapshots[p.Key]
		var liveData map[string]any
		if ok {
			var row struct {
				Data map[string]any `json:"data"`
			}
			if jsonErr := json.Unmarshal(snapshot.data, &row); jsonErr != nil || row.Data == nil {
				ok = false
			} else {
				liveData = row.Data
			}
		}
		switch {
		case !ok:
			ops[i].Apply = func() (string, any, error) {
				err := fmt.Errorf("item %s not found on the write plane", p.Key)
				return "failed", err.Error(), err
			}
			continue
		case snapshot.version <= 0:
			// Same fail-closed rule as the per-item path: the item fails, the
			// run continues.
			ops[i].Apply = func() (string, any, error) {
				err := fmt.Errorf("no write-plane version for %s; refusing to write without a version precondition", path)
				return "failed", err.Error(), err
			}
			continue
		}
		if conflict := enrichIdentityConflict(flags, &p, liveData); conflict != nil {
			ops[i].Apply = func() (string, any, error) { return "conflict", conflict, nil }
			continue
		}
		object := enrichFieldPatchBody(&p, liveData)
		if object == nil {
			ops[i].Apply = func() (string, any, error) { return "no_op", enrichAlreadyFilledReason(), nil }
			continue
		}
		object["key"] = p.Key
		object["version"] = snapshot.version
		revert, effective := p.revert, p.effective
		slots[i] = len(objects)
		objects = append(objects, object)
		ops[i].Revert = func() []mutation.Change { return revert }
		ops[i].Effective = func() []mutation.Change { return effective }
		ops[i].Detail["fields"] = sortedFieldNames(p.Fields)
	}
	if len(objects) == 0 {
		return nil, nil
	}
	updater := newBatchItemUpdater(c, "/items", "items.enrich", objects)
	for i, slot := range slots {
		ops[i].Apply = func() (string, any, error) { return updater.outcome(slot) }
		ops[i].Dispatched = func() bool { return updater.dispatched(slot) }
	}
	return updater, nil
}

// enrichBatchRunErr lets a request-level batch failure win over the engine's
// generic error, exactly as `items tags add --batch` does. Per-object
// rejections never reach updater.Err(), so a 412 stays that item's conflict, and
// a partly applied run keeps exit 13.
func enrichBatchRunErr(updater *batchItemUpdater, runErr error, flags *rootFlags) error {
	if updater == nil || isJournalBarrier(runErr) {
		return runErr
	}
	batchErr := updater.Err()
	if batchErr == nil {
		return runErr
	}
	if cliutil.ClassifyHTTPError(batchErr.Error()) == cliutil.HTTPErrConflict {
		return preferApplyErr(runErr, apiErr(redactedAPIError(batchErr, batchErr.Error(), liveSecrets(flags), "")))
	}
	return preferApplyErr(runErr, classifyAPIError(batchErr, flags))
}
