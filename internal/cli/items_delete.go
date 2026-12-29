// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func newItemsDeleteCmd(flags *rootFlags) *cobra.Command {
	var permanent bool
	var keysFrom string

	cmd := &cobra.Command{
		Use:   "delete <itemKey...> | --keys-from <file|->",
		Short: "Move one or more items to the trash",
		Long: `Move items to the trash, where 'zotio items restore' can bring them back.

This is a reversible trash operation (the item's "deleted" flag is set), matching
what 'zotio items trash' lists and 'zotio items restore' reverses.

Pass one or more item keys, or --keys-from (a file or '-' for stdin). Each key is
its own version-guarded write inside one plan and one journal run, so
'--max-changes' caps the run and 'zotio journal undo' restores every item at once.
Positional keys and --keys-from cannot be combined.

The '--permanent' flag instead destroys the items and their child attachments
outright. That cannot be undone by 'items restore' and requires --allow-destructive.`,
		// Use an item key placeholder, not a token.
		Example:     "  zotio items delete ABCD2345\n  zotio items delete ABCD2345 EFGH6789 --yes\n  zotio items delete --keys-from dead-imports.txt --yes",
		Annotations: map[string]string{"zotio:endpoint": "items.delete", "zotio:method": "PATCH", "zotio:path": "/items/{itemKey}"},
		// Positional keys or --keys-from, never both and never none: resolveKeys
		// refuses the mix and an empty list as usage errors, so a run cannot
		// silently do less than it was asked. Every key becomes its own op, so
		// the plan, --max-changes, the journal run and `journal undo` see each
		// item separately.
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			keys, keysErr := resolveTrashKeys(commandContext(cmd), args, keysFrom, cmd.InOrStdin())
			if keysErr != nil {
				return keysErr
			}
			// Read the write plane even in preview so 404s and already-trashed
			// items keep their usual meaning. A preview may leave the version
			// unresolved; an apply cannot send the write without a guard.
			c, clientErr := flags.newWriteClient()
			if clientErr != nil {
				return clientErr
			}
			// The destroyed-children count must not come from a cached page.
			c.NoCache = c.NoCache || permanent
			// Set when a permanent delete covers an attachment.
			attachments := false
			// Set when a permanent delete covers an item that can hold notes.
			mayHoldNotes := false
			links := map[string]itemLink{}
			plan := func(key string) (mutation.Op, error) {
				path := replacePathParam("/items/{itemKey}", "itemKey", key)
				kind := "item_trash"
				if permanent {
					kind = "item_delete"
				}
				op := mutation.Op{
					ID:   "items.delete:" + key,
					Key:  key,
					Kind: kind,
					// A permanent delete cannot be undone by items restore, so it must
					// pass the --allow-destructive gate. Trashing is reversible and does not.
					Destructive: permanent,
					// Boolean on purpose: the mirror must never replay a trash, and
					// "deleted" isn't in reverse.go's reversibleFields, so undo correctly refuses it.
					Changes: []mutation.Change{{Field: "deleted", Add: true}},
				}

				// Zotero requires If-Unmodified-Since-Version on both the DELETE
				// (HTTP 428 without it) and the trash PATCH. newWriteClient points at
				// the write target, so this version GET and the write hit the same
				// library (the Web API under hybrid routing) — correct even for an
				// item just created on the web and not yet synced local.
				//
				// A 404 here is NOT "already deleted" by default: a trashed item
				// still GETs fine with data.deleted=1, so a 404 means the key never
				// existed, was permanently destroyed, or was created moments ago
				// through the connector and has not yet propagated from the local
				// desktop up to this plane (~15-20s observed). Reporting success in
				// that window is a false success. Fail honestly instead (exit 3),
				// exactly like items tags add / items move do on the identical 404 —
				// UNLESS the caller opted into --ignore-missing, which exists
				// precisely to accept that risk for idempotent retries.
				//
				// Which of those states holds is asked, not guessed. A permanent
				// delete this installation already applied leaves a deletion marker,
				// written only after the write plane reported the delete applied
				// (ADR-0007), so a 404 for a marked key CONFIRMS that delete and is
				// an idempotent no-op. A live mirror row with no marker is the
				// inverse propagation window and stays a failure: the item is alive
				// on the read plane, so the message names that rather than reading
				// as "no such item".
				body, version, verErr := c.GetWithVersion(path, nil)
				op.ExpectedVersion = max(version, 0)
				if permanent && verErr == nil {
					links[key] = parseItemLink(body)
				}
				switch {
				case verErr != nil && strings.Contains(verErr.Error(), "HTTP 404") && flags.ignoreMissing:
					op.Changes = nil
					op.NoOpReason = map[string]any{
						"code":    "already_deleted",
						"message": "item does not exist on the write plane; --ignore-missing treats this as already done",
					}
				case verErr != nil && strings.Contains(verErr.Error(), "HTTP 404") && classifyWritePlaneAbsence(key) == absencePurgedHere:
					op.Changes = nil
					op.NoOpReason = map[string]any{
						"code": "already_deleted",
						"message": fmt.Sprintf("%s was already permanently deleted from the write plane by this installation, and the local mirror already records that; there is nothing left to delete",
							key),
					}
				case verErr != nil:
					if strings.Contains(verErr.Error(), "HTTP 404") && classifyWritePlaneAbsence(key) == absenceMirroredOnly {
						// The remedy goes to stderr, not into the error: an error
						// body is sanitized and truncated at 200 bytes
						// (cliutil.SanitizeErrorBodyWithSecrets), and the 404
						// evidence has to stay inside that budget so classifyAPIError
						// still reads the status and keeps this in the not-found
						// exit family.
						if flags.localWrites {
							fmt.Fprintf(cmd.ErrOrStderr(), "notice: %s is in the local mirror but not in Zotero desktop; `zotio sync --full` drops a stale row.\n", key)
							return op, classifyAPIError(fmt.Errorf("%s is mirrored on this machine but absent from Zotero desktop, so nothing was deleted: %w", key, verErr), flags)
						}
						fmt.Fprintf(cmd.ErrOrStderr(),
							"notice: %s is in this machine's local mirror, so it exists on the read plane while the write plane does not have it. An item created through the desktop connector reaches api.zotero.org only once Zotero syncs (~15-20s observed); retry after that. If Zotero has already synced, the mirror row is stale and `zotio sync --full` drops it.\n",
							key)
						return op, classifyAPIError(fmt.Errorf("%s is mirrored on this machine but absent from the write plane, so nothing was deleted: %w", key, verErr), flags)
					}
					return op, classifyAPIError(verErr, flags)
				case version <= 0 && resolveMutationMode(flags).Apply:
					return op, apiErr(fmt.Errorf("reading item version for %s: response did not include a version", key))
				case !permanent && itemAlreadyTrashed(body):
					// The write plane's own copy already carries deleted=1. Trashing
					// it again would be a redundant PATCH — real version churn and
					// journal noise for zero effect. --permanent is exempt:
					// destroying an already-trashed item is exactly what it is for.
					op.Changes = nil
					op.NoOpReason = map[string]any{
						"code":    "already_deleted",
						"message": "item is already in the trash",
					}
				default:
					if permanent {
						var item struct {
							Data struct {
								Title string `json:"title"`
							} `json:"data"`
						}
						if err := json.Unmarshal(body, &item); err != nil {
							return op, apiErr(fmt.Errorf("decoding item %s: %w", key, err))
						}
						var state undoItemState
						if err := json.Unmarshal(body, &state); err != nil {
							return op, apiErr(fmt.Errorf("decoding item %s: %w", key, err))
						}
						switch state.Data.ItemType {
						case "note", "annotation", "attachment":
						default:
							mayHoldNotes = true
						}
						destroyed, err := countDescendants(c, key, state, map[string]bool{key: true}, &attachments)
						if err != nil {
							return op, classifyAPIError(err, flags)
						}
						op.Changes = append(op.Changes,
							mutation.Change{Field: "title", Remove: item.Data.Title},
							mutation.Change{Field: "children", Remove: destroyed})
					}
				}

				op.Apply = func() (string, any, error) {
					var (
						status   string
						detail   any
						writeErr error
					)
					if permanent {
						// deleteWithVersionGuard reconciles an AMBIGUOUS delete by
						// re-reading the key and treating a 404 as applied. That is sound
						// here, and only here, because the version GET above already
						// proved the key was on this plane moments earlier: the absence
						// can only mean the delete landed.
						_, _, status, detail, writeErr = deleteWithVersionGuard(c, path, version)
					} else {
						// The trash flag, which items restore clears and items trash lists.
						// A hard DELETE here destroyed the item and its child attachments
						// outright while the help promised the trash.
						status, detail, writeErr = patchWithVersionGuard(c, path, map[string]any{"deleted": 1}, version)
					}
					if writeErr != nil {
						// The rare GET-then-write race: the item vanished in the moment
						// between the version read and this call.
						if flags.ignoreMissing && strings.Contains(writeErr.Error(), "HTTP 404") {
							return "no_op", map[string]any{
								"code":    "already_deleted",
								"message": "item was removed between the version read and the write; --ignore-missing treats this as already done",
							}, nil
						}
						return status, detail, writeErr
					}
					return status, detail, nil
				}
				return op, nil
			}
			ops := make([]mutation.Op, 0, len(keys))
			for _, key := range keys {
				op, planErr := plan(key)
				if planErr != nil {
					return planErr
				}
				ops = append(ops, op)
			}
			if permanent {
				ordered, err := orderDescendantsFirst(c, ops, links)
				if err != nil {
					return classifyAPIError(err, flags)
				}
				ops = ordered
				if mayHoldNotes {
					if err := requireNoteAccess(cmd.Context(), c, flags); err != nil {
						return err
					}
				}
			}
			env, runErr := runMutation(cmd.Context(), flags, "items.delete", ops)
			if attachments && isLocalZoteroAPI(c.BaseURL) {
				env.Warnings = append(env.Warnings, uncountedAnnotationsWarning)
			}
			if permanent && env.Mode == "preview" && !flags.quiet && wantsHumanTable(cmd.OutOrStdout(), flags) {
				for _, op := range ops {
					for _, change := range op.Changes {
						switch change.Field {
						case "title":
							fmt.Fprintf(cmd.OutOrStdout(), "Delete item %s: %q\n", op.Key, change.Remove)
						case "children":
							fmt.Fprintf(cmd.OutOrStdout(), "Child items destroyed: %v\n", change.Remove)
						}
					}
				}
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}

	cmd.Flags().BoolVar(&permanent, "permanent", false,
		"Destroy the item and its attachments outright instead of trashing it (irreversible; requires --allow-destructive)")
	cmd.Flags().StringVar(&keysFrom, "keys-from", "", "Read item keys from a file or '-' for stdin (lines or JSON), instead of positional keys")

	return cmd
}

var errNotesHidden = errors.New("the Zotero API key cannot read notes; allow notes access for the key")

// checkNoteAccess reports why notes may be missing from what c reads. The Web
// API leaves them out for a key without notes access; Zotero desktop does not.
func checkNoteAccess(ctx context.Context, c *client.Client, flags *rootFlags) error {
	if !strings.HasPrefix(c.BaseURL, zoteroWebAPIBase+"/") {
		return nil
	}
	canReadNotes, err := keyReadsNotes(ctx, c.Config, flags.timeout, duplicateResolveScopeFromBase(c.BaseURL))
	if err != nil {
		return fmt.Errorf("cannot verify that the API key can read notes: %w", err)
	}
	if !canReadNotes {
		return errNotesHidden
	}
	return nil
}

// requireNoteAccess refuses a permanent delete that could destroy notes which
// the plan cannot mention.
func requireNoteAccess(ctx context.Context, c *client.Client, flags *rootFlags) error {
	if err := checkNoteAccess(ctx, c, flags); err != nil {
		return preconditionErr(fmt.Errorf("notes under these items would be destroyed unseen: %w", err))
	}
	return nil
}

// The desktop API reports no children for an attachment and its /children route
// lists no annotations, so a count read there leaves them out.
const uncountedAnnotationsWarning = "the count of destroyed child items does not include annotations; counting them needs a Zotero Web API key"

// countDescendants counts what a permanent delete of item destroys below it,
// trashed rows included. meta.numChildren alone cannot say: the server omits it
// for EPUB and snapshot attachments, and it never counts grandchildren. The
// desktop also leaves trashed children out of it, so there a zero count proves
// nothing. seen holds the keys already counted; attachment is set when one of
// the items read is an attachment.
func countDescendants(c *client.Client, key string, item undoItemState, seen map[string]bool, attachment *bool) (int, error) {
	itemType := item.Data.ItemType
	if itemType == "" {
		itemType = item.ItemType
	}
	if itemType == "attachment" {
		*attachment = true
	}
	if itemType == "annotation" || (itemType == "attachment" && !item.annotatable()) || item.childless() && !isLocalZoteroAPI(c.BaseURL) {
		return 0, nil
	}
	const pageSize = 100
	path := replacePathParam("/items/{itemKey}", "itemKey", key) + "/children"
	count := 0
	for start := 0; ; start += pageSize {
		body, err := c.Get(path, map[string]string{"limit": strconv.Itoa(pageSize), "start": strconv.Itoa(start), "includeTrashed": "1"})
		if err != nil {
			return 0, fmt.Errorf("counting children of %s: %w", key, err)
		}
		page, err := decodeListPage[undoItemState](body, "children of "+key)
		if err != nil {
			return 0, apiErr(err)
		}
		for _, child := range page {
			childKey := child.Key
			if childKey == "" {
				childKey = child.Data.Key
			}
			if childKey == "" || seen[childKey] {
				continue
			}
			seen[childKey] = true
			below, err := countDescendants(c, childKey, child, seen, attachment)
			if err != nil {
				return 0, err
			}
			count += 1 + below
		}
		if len(page) < pageSize {
			return count, nil
		}
	}
}

// itemLink is what deletion order needs to know about an item.
type itemLink struct{ parent, itemType string }

func parseItemLink(body json.RawMessage) itemLink {
	return itemLink{parent: jsonStringField(body, "parentItem"), itemType: jsonStringField(body, "itemType")}
}

// orderDescendantsFirst moves each permanent delete's selected descendants
// ahead of it and otherwise keeps the order. Deleting a parent deletes its
// children on the server, so a later child delete would answer 404 and stop
// the run. links holds the items already read; only an annotation can sit two
// levels down, so its attachment is read when nothing else named it.
func orderDescendantsFirst(c *client.Client, ops []mutation.Op, links map[string]itemLink) ([]mutation.Op, error) {
	if len(ops) < 2 {
		return ops, nil
	}
	index := make(map[string]int, len(ops))
	for i, op := range ops {
		index[op.Key] = i
	}
	children := make(map[int][]int)
	for i, op := range ops {
		link := links[op.Key]
		parent := link.parent
		if _, selected := index[parent]; !selected && parent != "" && link.itemType == "annotation" {
			if _, known := links[parent]; !known {
				body, _, err := c.GetWithVersion(replacePathParam("/items/{itemKey}", "itemKey", parent), nil)
				switch {
				case err == nil:
					links[parent] = parseItemLink(body)
				case !strings.Contains(err.Error(), "HTTP 404"):
					return nil, err
				}
			}
		}
		// The nearest selected ancestor; seen guards a parent cycle.
		for seen := map[string]bool{}; parent != "" && !seen[parent]; parent = links[parent].parent {
			seen[parent] = true
			if ancestor, ok := index[parent]; ok {
				children[ancestor] = append(children[ancestor], i)
				break
			}
		}
	}
	ordered := make([]mutation.Op, 0, len(ops))
	emitted := make([]bool, len(ops))
	var emit func(int)
	emit = func(i int) {
		if emitted[i] {
			return
		}
		emitted[i] = true
		for _, child := range children[i] {
			emit(child)
		}
		ordered = append(ordered, ops[i])
	}
	for i := range ops {
		emit(i)
	}
	return ordered, nil
}

// itemAlreadyTrashed reports whether a Zotero item's own write-plane copy
// already carries deleted=1. Fails closed (false) on any unexpected shape,
// since the worst consequence of a false negative is a redundant PATCH, while
// a false positive would silently skip a real trash.
func itemAlreadyTrashed(body json.RawMessage) bool {
	trashed, _ := itemTrashState(body)
	return trashed
}

// itemTrashState reads an item's data.deleted flag. readable is false when the
// body does not say either way; an absent flag is how a live item reads.
func itemTrashState(body json.RawMessage) (trashed, readable bool) {
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Data == nil {
		return false, false
	}
	return trashFlagState(envelope.Data["deleted"])
}

// trashFlagState reads one decoded deleted value. Zotero's planes and older
// mirror rows spell it as an integer, a boolean or either one as a string. The
// mirror's own queries read an empty string as live, and so does this.
func trashFlagState(value any) (trashed, readable bool) {
	switch v := value.(type) {
	case nil:
		return false, true
	case bool:
		return v, true
	case float64:
		return v != 0, true
	case string:
		if v == "" {
			return false, true
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n != 0, true
		}
		b, err := strconv.ParseBool(strings.ToLower(v))
		return b, err == nil
	}
	return false, false
}

// trashFlag decodes a child row's deleted field in every spelling that
// trashFlagState reads. It refuses any other value rather than treating an
// unknown trash state as live.
type trashFlag int

func (f *trashFlag) UnmarshalJSON(raw []byte) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	trashed, readable := trashFlagState(value)
	if !readable {
		return fmt.Errorf("unreadable deleted flag %s", raw)
	}
	*f = 0
	if trashed {
		*f = 1
	}
	return nil
}
