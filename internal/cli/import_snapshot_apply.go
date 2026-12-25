// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

type snapshotBatchOutcome struct {
	status     string
	reason     any
	dispatched bool
}

type snapshotBatch struct {
	writes   []*snapshotWrite
	outcomes []snapshotBatchOutcome
	err      error // definitive request-level failure, not a per-object conflict
}

type snapshotApply struct {
	client  *client.Client
	archive snapshotArchive
	target  snapshotArchive
	graph   snapshotGraph
	states  map[snapshotRef]string
	summary *snapshotImportSummary
	secrets []string
}

func (a snapshotApply) operations(groups [][]*snapshotWrite) ([]mutation.Op, []*snapshotBatch) {
	count := 0
	for _, group := range groups {
		count += len(group)
	}
	ops := make([]mutation.Op, 0, count)
	batches := make([]*snapshotBatch, 0, len(groups))
	for _, group := range groups {
		batch := &snapshotBatch{writes: group}
		batches = append(batches, batch)
		for i, write := range group {
			kind := "snapshot_" + write.ref.resource + "_" + write.action
			if write.ref.resource == snapshotItems && write.action == "create" {
				kind = "import_create" // Journal undo trashes a confirmed item create.
			}
			op := mutation.Op{
				ID:              write.ref.id(),
				Key:             write.ref.key,
				Kind:            kind,
				ExpectedVersion: write.current.version,
				Destructive:     write.action == "update",
				Changes:         write.changes,
				Apply: func() (string, any, error) {
					if batch.outcomes == nil {
						a.post(batch)
					}
					outcome := batch.outcomes[i]
					if detail, ok := outcome.reason.(map[string]any); ok && outcome.status == "failed" {
						if code, _ := detail["code"].(int); code > 0 {
							return outcome.status, detail, batchRefusal(fmt.Sprint(detail["message"]), code)
						}
					}
					return outcome.status, outcome.reason, nil
				},
				Dispatched: func() bool { return batch.outcomes != nil && batch.outcomes[i].dispatched },
			}
			if memberships, _ := write.body["collections"].([]any); write.action == "update" && len(memberships) > 0 {
				op.Effective = func() []mutation.Change { return write.changes }
			}
			ops = append(ops, op)
		}
	}
	return ops, batches
}

func (a snapshotApply) post(batch *snapshotBatch) {
	batch.outcomes = make([]snapshotBatchOutcome, len(batch.writes))
	body := make([]map[string]any, 0, len(batch.writes))
	indices := make([]int, 0, len(batch.writes))
	resource := batch.writes[0].ref.resource
	for i, write := range batch.writes {
		ref := write.ref
		if skip := snapshotBlockedParent(ref, a.archive, a.target, a.graph, a.states, true); skip != nil {
			a.noteSkipped(write, *skip)
			batch.outcomes[i] = snapshotBatchOutcome{status: "skipped", reason: map[string]any{
				"key": ref.key, "reason": skip.Reason, "parent_key": skip.ParentKey,
				"parent_resource": skip.ParentResource, "parent_status": skip.ParentStatus,
				"message": fmt.Sprintf("%s: parent %s %s has status %s", ref.key, skip.ParentResource, skip.ParentKey, skip.ParentStatus),
			}}
			continue
		}
		if resource == snapshotItems && !a.prepareMemberships(write) {
			skip := snapshotImportSkip{Key: ref.key, Resource: resource, Reason: "collection_dependency_failed", Collections: write.blockedCollections}
			a.noteSkipped(write, skip)
			batch.outcomes[i] = snapshotBatchOutcome{status: "skipped", reason: write.membershipReason(false)}
			continue
		}
		indices = append(indices, i)
		body = append(body, write.body)
	}
	if len(body) == 0 {
		return
	}

	// The key and version in every object guard against repeating a write.
	// No write token: it would add nothing to those per-object guards, and a
	// rerun would be refused as a whole.
	data, status, err := a.client.PostVersionedObjects("/"+resource, body)
	if err != nil {
		message := redactedAPIError(err, err.Error(), a.secrets, "").Error()
		ambiguous := client.IsAmbiguousWriteError(err)
		for _, i := range indices {
			write := batch.writes[i]
			switch {
			case ambiguous:
				batch.outcomes[i] = unknownSnapshotWrite(write, message)
			case status == http.StatusPreconditionFailed || status == http.StatusPreconditionRequired:
				batch.outcomes[i] = snapshotRejection(write.ref.key, "conflict", status, message, true)
			default:
				batch.outcomes[i] = snapshotRejection(write.ref.key, "failed", status, message, status != 0)
			}
			a.states[write.ref] = batch.outcomes[i].status
		}
		if !ambiguous && status != http.StatusPreconditionFailed && status != http.StatusPreconditionRequired {
			batch.err = err
		}
		return
	}

	if err := checkBatchEnvelope(data, len(indices)); err != nil {
		for _, i := range indices {
			write := batch.writes[i]
			batch.outcomes[i] = unknownSnapshotWrite(write, err.Error())
			a.states[write.ref] = batch.outcomes[i].status
		}
		return
	}
	var receipts struct {
		Successful map[string]json.RawMessage `json:"successful"`
		Success    map[string]json.RawMessage `json:"success"`
		Unchanged  map[string]json.RawMessage `json:"unchanged"`
		Failed     map[string]json.RawMessage `json:"failed"`
	}
	// checkBatchEnvelope has already checked the map structure. Decode each
	// entry independently so one bad receipt cannot obscure a sibling result.
	_ = json.Unmarshal(data, &receipts)
	failures := decodeBatchWriteResponse(data).Failed
	for pos, i := range indices {
		write := batch.writes[i]
		index := strconv.Itoa(pos)
		var outcome snapshotBatchOutcome
		switch failure, rejected := failures[index]; {
		case rejected:
			if failure.Malformed || !snapshotReceiptKeyMatches(receipts.Failed[index], write.ref.key, true) {
				outcome = unknownSnapshotWrite(write, "batch response could not attribute its failure receipt")
				break
			}
			if failure.Code == http.StatusPreconditionFailed && write.action == "create" && a.verifyExistingCreate(write) {
				a.summary.count(resource, write.itemType, "create", -1)
				a.summary.count(resource, write.itemType, "unchanged", 1)
				outcome = snapshotBatchOutcome{"no_op", map[string]any{"key": write.ref.key, "message": "The object now exists and matches the snapshot."}, true}
				break
			}
			status := "failed"
			if failure.Code == http.StatusPreconditionFailed || failure.Code == http.StatusPreconditionRequired {
				status = "conflict"
			}
			message := redactedAPIError(nil, failure.Message, a.secrets, "").Error()
			outcome = snapshotRejection(write.ref.key, status, failure.Code, message, true)
		case receipts.Unchanged[index] != nil:
			if !snapshotReceiptKeyMatches(receipts.Unchanged[index], write.ref.key, false) {
				outcome = unknownSnapshotWrite(write, "batch response could not attribute its unchanged receipt")
			} else if write.action == "update" && a.verifyUnchanged(write) {
				outcome = snapshotBatchOutcome{"no_op", map[string]any{"key": write.ref.key}, true}
			} else {
				outcome = snapshotRejection(write.ref.key, "conflict", 0, "Zotero left the object unchanged and did not confirm the requested state", true)
			}
		default:
			full, compact := receipts.Successful[index], receipts.Success[index]
			if (full != nil || compact != nil) && (full == nil || snapshotReceiptKeyMatches(full, write.ref.key, false)) &&
				(compact == nil || snapshotReceiptKeyMatches(compact, write.ref.key, false)) {
				outcome = snapshotBatchOutcome{"applied", map[string]any{"key": write.ref.key}, true}
			} else {
				outcome = unknownSnapshotWrite(write, "batch response did not confirm the requested key")
			}
		}
		if len(write.blockedCollections) > 0 && (outcome.status == "applied" || outcome.status == "no_op") {
			outcome.reason = write.membershipReason(outcome.status == "applied")
		}
		batch.outcomes[i] = outcome
		a.states[write.ref] = outcome.status
	}
}

func snapshotReceiptKeyMatches(raw json.RawMessage, key string, optional bool) bool {
	var scalar string
	if json.Unmarshal(raw, &scalar) == nil && scalar != "" {
		return scalar == key
	}
	var obj struct {
		Key *string `json:"key"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	if obj.Key == nil {
		return optional
	}
	return *obj.Key == key
}

func snapshotRejection(key, status string, code int, message string, sent bool) snapshotBatchOutcome {
	return snapshotBatchOutcome{status, map[string]any{"key": key, "code": code, "message": key + ": " + message}, sent}
}

func unknownSnapshotWrite(write *snapshotWrite, message string) snapshotBatchOutcome {
	detail := unknownWriteOutcome(write.ref.key+": "+message+"; Zotero may have applied this write. Re-run the command to read the current target. Objects that landed will match by key.", write.body)
	detail["key"] = write.ref.key
	return snapshotBatchOutcome{"conflict", detail, true}
}

func (a snapshotApply) readCurrent(write *snapshotWrite) snapshotRecord {
	raw, err := a.client.Get("/"+write.ref.resource+"/"+write.ref.key, nil)
	if err != nil {
		return snapshotRecord{}
	}
	current, identity, err := decodeSnapshotRecord(write.ref.resource, raw, false)
	if err != nil || current.key != write.ref.key || identity != "" && identity != a.summary.Target {
		return snapshotRecord{}
	}
	return current
}

func (a snapshotApply) verifyExistingCreate(write *snapshotWrite) bool {
	current := a.readCurrent(write)
	if current.data == nil || write.itemType == "attachment" && stringFromMap(current.data, "linkMode") != stringFromMap(write.body, "linkMode") {
		return false
	}
	requested := snapshotRecord{key: write.ref.key, data: write.body}
	patch, _ := projectSnapshotRecord(requested, current, a.summary.Mode == "copy", strings.HasPrefix(a.summary.Target, "groups/"))
	return patch == nil
}

func (a snapshotApply) verifyUnchanged(write *snapshotWrite) bool {
	current := a.readCurrent(write)
	if current.data == nil {
		return false
	}
	// Compare only the fields that this request sent. The Web API merges
	// writes, so another edit outside those fields need not block the child.
	for field, want := range write.body {
		if field == "key" || field == "version" {
			continue
		}
		got := current.data[field]
		if got == nil {
			got = emptySnapshotField(field, want)
		}
		if !snapshotFieldEqual(field, got, want) {
			return false
		}
	}
	return true
}

func (a snapshotApply) noteSkipped(write *snapshotWrite, skip snapshotImportSkip) {
	a.summary.Skips = append(a.summary.Skips, skip)
	a.summary.count(write.ref.resource, write.itemType, write.action, -1)
	a.summary.count(write.ref.resource, write.itemType, "skipped", 1)
	a.states[write.ref] = "skipped"
}

func (a snapshotApply) prepareMemberships(write *snapshotWrite) bool {
	memberships, _ := write.body["collections"].([]any)
	if len(memberships) == 0 {
		return true
	}
	if write.action == "create" {
		filtered := filterSnapshotMemberships(write.ref.key, memberships, a.archive, a.target, a.states, a.summary, true)
		if len(filtered) != len(memberships) {
			write.body["collections"] = filtered
		}
		return true
	}
	for _, member := range memberships {
		if key := member.(string); snapshotMembershipFailure(key, a.archive, a.target, a.states, true) != "" {
			write.blockedCollections = append(write.blockedCollections, key)
		}
	}
	if len(write.blockedCollections) == 0 {
		return true
	}
	// Replacing with a subset could unfile the item when its new destination
	// failed. Keep its memberships intact but still send its unrelated edits.
	delete(write.body, "collections")
	effective := make([]mutation.Change, 0, len(write.changes)-1)
	for _, change := range write.changes {
		if change.Field != "collections" {
			effective = append(effective, change)
		}
	}
	write.changes = effective
	a.summary.warn("%s: kept existing memberships because these collections could not be created: %s", write.ref.key, strings.Join(write.blockedCollections, ", "))
	return len(effective) > 0
}

func (w *snapshotWrite) membershipReason(partial bool) map[string]any {
	return map[string]any{
		"key": w.ref.key, "reason": "collection_dependency_failed", "partial": partial,
		"collections": w.blockedCollections, "message": fmt.Sprintf("%s: kept existing memberships because these collections could not be created: %s", w.ref.key, strings.Join(w.blockedCollections, ", ")),
	}
}
