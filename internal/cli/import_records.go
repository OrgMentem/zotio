// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// importRecord is one parsed JSONL record of `import <resource>`.
type importRecord struct {
	body   map[string]any
	line   int
	key    string // client-supplied key; "" when Zotero assigns one
	update bool   // keyed with a non-zero version: an upsert guarded by it
	parent string // parentItem or parentCollection key; "" for none
}

func (r importRecord) label(index int) string {
	return fmt.Sprintf("record %d (line %d)", index+1, r.line)
}

// importParentField names the field through which a record of resource
// references its parent, or "" for a resource without parents.
func importParentField(resource string) string {
	switch resource {
	case "items":
		return "parentItem"
	case "collections":
		return "parentCollection"
	}
	return ""
}

func importKeyKind(resource string) string {
	switch resource {
	case "items":
		return "item"
	case "collections":
		return "collection"
	}
	return "search"
}

// prepareImportRecord unwraps an API envelope ({key, version, library, links,
// meta, data}, as `export` writes it) to its data object with the `items
// create` rule: an envelope key needs a matching data.key. A version on the
// envelope must match data.version, or fills it in when data has none.
//
// A keyed record with no version or version 0 is a create and is sent with
// version 0; a keyed record with a non-zero version is an upsert guarded by
// that version and is sent as is, as is any version on a record without a
// key. body must be decoded with UseNumber. A record is returned with an
// error too, so the children of an invalid record are refused, not sent.
func prepareImportRecord(resource string, body map[string]any, line int) (importRecord, error) {
	rec := importRecord{body: body, line: line}
	kind := importKeyKind(resource)
	if data, ok := body["data"].(map[string]any); ok {
		if envelopeKey, outer := body["key"]; outer {
			dataKey, inner := data["key"]
			outerKey, outerString := envelopeKey.(string)
			innerKey, innerString := dataKey.(string)
			if !inner {
				return rec, fmt.Errorf("envelope key %v requires a matching data.key, but data.key is missing", envelopeKey)
			}
			if !outerString || !innerString || outerKey != innerKey {
				return rec, fmt.Errorf("envelope key %v does not match data.key %v", envelopeKey, dataKey)
			}
		}
		if version, outer := body["version"]; outer {
			if dataVersion, inner := data["version"]; !inner {
				data["version"] = version
			} else if fmt.Sprint(version) != fmt.Sprint(dataVersion) {
				return rec, fmt.Errorf("envelope version %v does not match data.version %v", version, dataVersion)
			}
		}
		if _, nested := data["data"].(map[string]any); nested {
			return rec, errors.New("a record accepts only one data wrapper")
		}
		rec.body = data
	}
	if field := importParentField(resource); field != "" {
		rec.parent, _ = rec.body[field].(string)
	}
	if raw, ok := rec.body["key"]; ok {
		var isString bool
		if rec.key, isString = raw.(string); !isString {
			return rec, fmt.Errorf("a Zotero %s key must be a string", kind)
		}
		if err := validateKeyArg(kind, rec.key); err != nil {
			return rec, err
		}
		if version, ok := rec.body["version"]; ok && !isItemsCreateZeroVersion(version) {
			rec.update = true
		} else {
			rec.body["version"] = 0
		}
	}
	return rec, useItemsCreateLegacyNumbers(rec.body)
}

// importPlan is the send order of `import <resource>`: every record whose
// parent is another input record follows that parent, in a later request.
type importPlan struct {
	order     []int          // record indexes in send order
	depth     []int          // parent records above each record in the input
	parentIdx []int          // input record that creates the parent, or -1
	local     map[int]string // records that are never sent, with the reason
}

// planImportOrder orders keyed records by their depth in the input's parent
// tree, then appends the records without a key in input order: nothing can
// name a record without a key as its parent, so they depend on no later
// record. invalid holds the records that failed validation; a record in a
// parent cycle, or below an invalid record or a cycle, is never sent.
func planImportOrder(resource string, recs []importRecord, invalid map[int]string) importPlan {
	n := len(recs)
	plan := importPlan{depth: make([]int, n), parentIdx: make([]int, n), local: invalid}
	field := importParentField(resource)
	owner := make(map[string]int, n)
	for i, rec := range recs {
		if rec.key == "" {
			continue
		}
		if first, dup := owner[rec.key]; dup {
			if _, bad := plan.local[i]; !bad {
				plan.local[i] = fmt.Sprintf("key %s is already created by %s", rec.key, recs[first].label(first))
			}
			continue
		}
		owner[rec.key] = i
	}
	for i, rec := range recs {
		plan.parentIdx[i] = -1
		if p, ok := owner[rec.parent]; ok && rec.parent != "" {
			plan.parentIdx[i] = p
		}
	}

	const (
		unvisited = iota
		onStack
		done
	)
	state := make([]uint8, n)
	var stack []int
	var visit func(i int)
	visit = func(i int) {
		state[i] = onStack
		stack = append(stack, i)
		if p := plan.parentIdx[i]; p >= 0 {
			switch state[p] {
			case unvisited:
				visit(p)
			case onStack:
				at := len(stack) - 1
				for stack[at] != p {
					at--
				}
				cycle := make([]string, 0, len(stack)-at+1)
				for _, m := range stack[at:] {
					cycle = append(cycle, recs[m].label(m))
				}
				cycle = append(cycle, recs[p].label(p))
				reason := fmt.Sprintf("%s cycle: %s", field, strings.Join(cycle, " -> "))
				for _, m := range stack[at:] {
					plan.local[m] = reason
				}
			}
			if _, bad := plan.local[i]; !bad {
				if _, parentBad := plan.local[p]; parentBad {
					plan.local[i] = fmt.Sprintf("parent %s is %s, which cannot be imported", recs[i].parent, recs[p].label(p))
				} else {
					plan.depth[i] = plan.depth[p] + 1
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[i] = done
	}
	for i := range recs {
		if state[i] == unvisited {
			visit(i)
		}
	}

	var unkeyed []int
	for i, rec := range recs {
		if _, bad := plan.local[i]; bad {
			continue
		}
		if rec.key == "" {
			unkeyed = append(unkeyed, i)
		} else {
			plan.order = append(plan.order, i)
		}
	}
	sort.SliceStable(plan.order, func(a, b int) bool {
		return plan.depth[plan.order[a]] < plan.depth[plan.order[b]]
	})
	plan.order = append(plan.order, unkeyed...)
	return plan
}

// importChunk is one write request: up to zoteroBatchWriteMax records of one
// key class and, for keyed records, one depth, so a parent always lands in an
// earlier request than its children.
type importChunk struct {
	start, end int // positions in importPlan.order
	keyed      bool
}

func importChunks(recs []importRecord, plan importPlan) []importChunk {
	var chunks []importChunk
	for start := 0; start < len(plan.order); {
		first := plan.order[start]
		keyed := recs[first].key != ""
		end := start + 1
		for end < min(start+zoteroBatchWriteMax, len(plan.order)) {
			next := plan.order[end]
			if (recs[next].key != "") != keyed || (keyed && plan.depth[next] != plan.depth[first]) {
				break
			}
			end++
		}
		chunks = append(chunks, importChunk{start: start, end: end, keyed: keyed})
		start = end
	}
	return chunks
}

// importBatch builds the ops of `import <resource>` in send order: one op per
// record, where each chunk's first Apply sends the chunk and every op reads
// its own outcome from that response.
type importBatch struct {
	flags    *rootFlags
	client   itemsCreateWebPoster // nil in a preview
	resource string
	path     string
	recs     []importRecord
	plan     importPlan
	status   []string // last Apply status per record index
}

func (b *importBatch) ops() []mutation.Op {
	b.status = make([]string, len(b.recs))
	ops := make([]mutation.Op, len(b.plan.order))
	for number, ch := range importChunks(b.recs, b.plan) {
		for pos := ch.start; pos < ch.end; pos++ {
			r := b.plan.order[pos]
			rec := b.recs[r]
			detail := map[string]any{"request": number + 1, "record": r + 1, "line": rec.line}
			if rec.parent != "" {
				detail["parent"] = rec.parent
			}
			ops[pos] = mutation.Op{
				ID:   fmt.Sprintf("import.%s:%03d", b.resource, r+1),
				Key:  rec.key,
				Kind: b.resource + "_create",
				Changes: []mutation.Change{
					{Field: "endpoint", Add: "POST " + b.path},
					{Field: "record", Add: rec.body},
				},
				Detail: detail,
			}
		}
		b.attachChunk(ops[ch.start:ch.end], ch, number+1)
	}
	return ops
}

func (b *importBatch) attachChunk(ops []mutation.Op, ch importChunk, number int) {
	members := b.plan.order[ch.start:ch.end]
	var (
		executed   bool
		dispatched bool
		transport  error // Zotero did not accept the request
		unknown    error // the request or its response leaves the outcome unproven
		blocked    = map[int]string{}
		slot       = map[int]int{}
		failed     map[string]batchWriteFailure
		unchanged  map[string]json.RawMessage
		keys       map[string]string
	)
	operation := "import " + b.resource
	unknownRefusal := func(location string, cause error) error {
		if ch.keyed {
			return fmt.Errorf("%s, %s: the write outcome is unknown: %w; check the keys in Zotero before retrying", operation, location, cause)
		}
		return ambiguousCreateRefusal(operation, location, cause)
	}
	dispatch := func() {
		var body []map[string]any
		var labels []string
		for _, r := range members {
			// A parent sent in an earlier request that Zotero rejected cannot
			// have a child; sending it would only add a second rejection.
			if p := b.plan.parentIdx[r]; p >= 0 && b.status[p] == "failed" {
				blocked[r] = fmt.Sprintf("parent %s is %s, which was not created", b.recs[r].parent, b.recs[p].label(p))
				continue
			}
			slot[r] = len(body)
			body = append(body, b.recs[r].body)
			labels = append(labels, strconv.Itoa(r+1))
		}
		if len(body) == 0 {
			return
		}
		location := fmt.Sprintf("request %d (records %s)", number, strings.Join(labels, ", "))
		var data json.RawMessage
		var status int
		var err error
		if ch.keyed {
			data, status, err = b.client.PostVersionedObjects(b.path, body)
		} else {
			token := createBatchWriteToken("import."+b.resource, strconv.Itoa(ch.start), body)
			data, status, err = b.client.PostWithHeaders(b.path, body, map[string]string{"Zotero-Write-Token": token})
		}
		dispatched = status != 0 || client.IsAmbiguousWriteError(err)
		if err != nil {
			if isCommittedCreateConflict(err) {
				unknown = unknownRefusal(location, err)
			} else {
				transport = classifyAPIError(err, b.flags)
			}
			return
		}
		// HTTP status alone does not prove the write: require a batch
		// envelope attributing every sent record.
		if envErr := checkBatchEnvelope(data, len(body)); envErr != nil {
			unknown = unknownRefusal(location, envErr)
			return
		}
		failed = decodeBatchWriteResponse(data).Failed
		var response struct {
			Unchanged map[string]json.RawMessage `json:"unchanged"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			unknown = unknownRefusal(location, fmt.Errorf("cannot read unchanged records: %w", err))
			return
		}
		unchanged = response.Unchanged
		keys = itemsCreateKeysByIndex(data)
	}
	outcome := func(r int) (string, any, error) {
		rec := b.recs[r]
		unknownOutcome := func(err error) (string, any, error) {
			reason := map[string]any{"committed": true, "outcome": "unknown", "message": err.Error()}
			if rec.key != "" {
				reason["key"] = rec.key
			}
			return "conflict", reason, err
		}
		if reason, ok := blocked[r]; ok {
			return "failed", nil, errors.New(reason)
		}
		if transport != nil {
			return "failed", nil, transport
		}
		if unknown != nil {
			return unknownOutcome(unknown)
		}
		index := strconv.Itoa(slot[r])
		if failure, ok := failed[index]; ok {
			if failure.Malformed {
				return unknownOutcome(unknownRefusal(rec.label(r), errors.New("the batch response carried a malformed failure entry")))
			}
			if rec.key != "" && failure.Code == http.StatusPreconditionFailed {
				if rec.update {
					message := fmt.Sprintf("%s key %s changed after version %v; Zotero did not modify it", importKeyKind(b.resource), rec.key, rec.body["version"])
					return "conflict", map[string]any{"key": rec.key, "message": message}, nil
				}
				return b.existing(rec)
			}
			message := fmt.Sprintf("zotero rejected the record (code %d): %s", failure.Code, failure.Message)
			if rec.parent != "" && b.plan.parentIdx[r] < 0 && strings.Contains(failure.Message, rec.parent) {
				message += fmt.Sprintf("; parent %s is not in the input, so it must already exist in the target library", rec.parent)
			}
			if rec.update && (failure.Code == http.StatusNotFound || strings.Contains(failure.Message, rec.key)) {
				message += fmt.Sprintf("; a non-zero version updates an existing %s, and key %s is not in this library: to copy a library or restore an archive into another library, use zotio import snapshot", importKeyKind(b.resource), rec.key)
			}
			return "failed", nil, batchRefusal(message, failure.Code)
		}
		if raw, ok := unchanged[index]; ok {
			if rec.key != "" && !rec.update {
				return b.existing(rec)
			}
			var key string
			if json.Unmarshal(raw, &key) != nil || key == "" {
				key = rec.key
			}
			if key == "" {
				return "no_op", nil, nil
			}
			return "no_op", map[string]any{"key": key}, nil
		}
		key := keys[index]
		if key == "" {
			return unknownOutcome(unknownRefusal(rec.label(r), errors.New("could not read the created key from the response")))
		}
		if rec.key != "" && key != rec.key {
			return unknownOutcome(unknownRefusal(rec.label(r), fmt.Errorf("the API reported a different key %q", key)))
		}
		return "applied", map[string]any{"key": key}, nil
	}
	for i, r := range members {
		// A stop drains the outcomes of this request, not the next one.
		ops[i].Dispatched = func() bool { return dispatched }
		ops[i].Apply = func() (string, any, error) {
			if !executed {
				executed = true
				dispatch()
			}
			status, reason, err := outcome(r)
			b.status[r] = status
			return status, reason, err
		}
	}
}

// existing reports a keyed record whose key Zotero already holds.
func (b *importBatch) existing(rec importRecord) (string, any, error) {
	message := fmt.Sprintf("%s key %s already exists; Zotero did not modify it", importKeyKind(b.resource), rec.key)
	return "conflict", map[string]any{"key": rec.key, "message": message}, nil
}
