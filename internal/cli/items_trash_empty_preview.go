// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// describeTrashDeletes adds title, item_type, date_modified and children to each
// planned delete, so the plan names what it destroys. children counts every
// descendant, as items delete --permanent does. unlisted is how many descendants
// have no delete of their own in ops; no gate sees them. attachments is set when
// one of the items read is an attachment.
func describeTrashDeletes(c *client.Client, ops []mutation.Op, entries []json.RawMessage) (unlisted int, attachments bool, err error) {
	rows := make(map[string]json.RawMessage, len(entries))
	hasTrashedChild := make(map[string]bool)
	for _, entry := range entries {
		rows[jsonStringField(entry, "key")] = entry
		if parent := jsonStringField(entry, "parentItem"); parent != "" {
			hasTrashedChild[parent] = true
		}
	}
	selected := make(map[string]bool, len(ops))
	for _, op := range ops {
		selected[op.Key] = true
	}
	extra := make(map[string]bool)
	for i := range ops {
		key := ops[i].Key
		row := rows[key]
		var state undoItemState
		if err := json.Unmarshal(row, &state); err != nil {
			return 0, false, apiErr(fmt.Errorf("decoding trashed item %s: %w", key, err))
		}
		if hasTrashedChild[key] {
			// The listing itself disproves a zero count, so make the walk look.
			state.Meta.NumChildren = nil
		}
		below := map[string]bool{key: true}
		destroyed, err := countDescendants(c, key, state, below, &attachments)
		if err != nil {
			return 0, false, err
		}
		for child := range below {
			if !selected[child] {
				extra[child] = true
			}
		}
		ops[i].Changes = append(ops[i].Changes,
			mutation.Change{Field: "title", Remove: jsonStringField(row, "title")},
			mutation.Change{Field: "item_type", Remove: jsonStringField(row, "itemType")},
			mutation.Change{Field: "date_modified", Remove: jsonStringField(row, "dateModified")},
			mutation.Change{Field: "children", Remove: destroyed})
	}
	return len(extra), attachments, nil
}

// printTrashDeletePreview writes one line per planned delete for a terminal,
// capped like the operation rows that follow it.
func printTrashDeletePreview(w io.Writer, ops []mutation.Op) {
	const maxRows = 50
	for i, op := range ops {
		if i == maxRows {
			fmt.Fprintf(w, "… %d more; use --json for the full list\n", len(ops)-maxRows)
			return
		}
		fields := make(map[string]any, len(op.Changes))
		for _, change := range op.Changes {
			fields[change.Field] = change.Remove
		}
		if fields["children"] == nil {
			continue // the nothing_to_empty no-op
		}
		fmt.Fprintln(w, SanitizeForTerminal(fmt.Sprintf("Delete %s %s: %q, modified %s, child items destroyed: %v",
			fields["item_type"], op.Key, fields["title"], fields["date_modified"], fields["children"])))
	}
}
