// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

func newItemsUpdateCmd(flags *rootFlags) *cobra.Command {
	var bodyTitle string
	var bodyAbstractNote string
	var bodyTags string
	var bodyCollections string
	var bodyExtra string
	var stdinBody bool

	cmd := &cobra.Command{
		Use:   "update <itemKey>",
		Short: "Update a specific item",
		// Use an item-key placeholder, not an API-token placeholder.
		Example:     "  zotio items update ABCD2345 --title \"Updated title\"",
		Annotations: map[string]string{"zotio:endpoint": "items.update", "zotio:method": "PATCH", "zotio:path": "/items/{itemKey}"},
		// One key per run. Cobra's default for a command with no subcommands is
		// ArbitraryArgs, so `items update K1 K2` used to update K1 and drop K2
		// on the floor: the request path, the op id and the whole envelope are
		// built from args[0] alone, and nothing reported the ignored keys. An
		// update that reports one item as the whole result must not silently do
		// less than it was asked, and a missing key is a usage error, not a help
		// request that exits 0.
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// replacePathParam percent-encodes the key as a single path segment;
			// pre-escaping here would double-encode it.
			path := replacePathParam("/items/{itemKey}", "itemKey", args[0])
			var body map[string]any
			var suppliedVersion int
			if stdinBody {
				var ignored []string
				for _, name := range []string{"title", "abstract-note", "tags", "collections", "extra"} {
					if cmd.Flags().Changed(name) {
						ignored = append(ignored, "--"+name)
					}
				}
				if len(ignored) > 0 {
					return usageErr(fmt.Errorf("--stdin supplies the whole request body; remove %s", strings.Join(ignored, ", ")))
				}
				stdinData, err := readStdinUTF8(cmd)
				if err != nil {
					return err
				}
				var jsonBody map[string]any
				if err := json.Unmarshal(stdinData, &jsonBody); err != nil {
					return usageErr(fmt.Errorf("parsing stdin JSON: %w", err))
				}
				if jsonBody == nil {
					return usageErr(fmt.Errorf("--stdin must contain a JSON object of item fields"))
				}
				body = jsonBody
				if _, supplied := body["version"]; supplied {
					// Accept 3.0 and 3e0, but never round a fractional guard to 3.
					var raw map[string]json.RawMessage
					if err := json.Unmarshal(stdinData, &raw); err != nil {
						return usageErr(fmt.Errorf("parsing stdin JSON: %w", err))
					}
					version, ok := new(big.Rat).SetString(string(raw["version"]))
					if !ok || version.Sign() <= 0 || !version.IsInt() || version.Num().BitLen() >= strconv.IntSize {
						return usageErr(fmt.Errorf("version must be a positive integer"))
					}
					suppliedVersion = int(version.Num().Int64())
				}
			} else {
				body = map[string]any{}
				// Changed, not != "": an explicit empty value is how an operator
				// clears a field, and testing the value would drop it silently
				// and report success while the old text stayed.
				if cmd.Flags().Changed("title") {
					body["title"] = bodyTitle
				}
				if cmd.Flags().Changed("abstract-note") {
					body["abstractNote"] = bodyAbstractNote
				}
				for name, value := range map[string]string{"tags": bodyTags, "collections": bodyCollections} {
					if value == "" && cmd.Flags().Changed(name) {
						return usageErr(fmt.Errorf("--%s is empty; pass [] to clear the list", name))
					}
				}
				if bodyTags != "" {
					var parsedTags any
					if err := json.Unmarshal([]byte(bodyTags), &parsedTags); err != nil {
						return usageErr(fmt.Errorf("parsing --tags JSON: %w", err))
					}
					body["tags"] = parsedTags
				}
				if bodyCollections != "" {
					var parsedCollections any
					if err := json.Unmarshal([]byte(bodyCollections), &parsedCollections); err != nil {
						return usageErr(fmt.Errorf("parsing --collections JSON: %w", err))
					}
					body["collections"] = parsedCollections
				}
				if cmd.Flags().Changed("extra") {
					body["extra"] = bodyExtra
				}
			}

			if err := validateItemLists(body, "items.update"); err != nil {
				return err
			}

			// Keep the planning read live in both modes: a missing item still
			// fails, and previews can show the current values of replaced lists.
			// A preview can leave expected_version at 0 when the read has no
			// version. An apply needs the version: it guards the PATCH, so an edit
			// made after this read is a conflict, not a silent overwrite.
			writeClient, err := flags.newWriteClient()
			if err != nil {
				return err
			}
			currentBody, readVersion, err := writeClient.GetFromWriteBaseWithVersionContext(cmd.Context(), path, nil)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if readVersion <= 0 && resolveMutationMode(flags).Apply {
				return apiErr(fmt.Errorf("reading item version for %s: response did not include a version", args[0]))
			}
			var current map[string]any
			if err := json.Unmarshal(currentBody, &current); err != nil {
				return apiErr(fmt.Errorf("decoding current item: %w", err))
			}
			currentData, _ := current["data"].(map[string]any)
			// Filing detaches a child unless the body asks for that.
			if filing, _ := body["collections"].([]any); len(filing) > 0 && body["parentItem"] != false {
				if err := refuseChildFiling(args[0], currentBody); err != nil {
					return err
				}
			}
			filed := importItemCollectionKeys(currentData)
			var targets []string
			for _, key := range importItemCollectionKeys(body) {
				if !slices.Contains(filed, key) {
					targets = append(targets, key)
				}
			}
			if err := refuseTrashedTargets(flags, true, targets...); err != nil {
				return err
			}
			if parent, _ := body["parentItem"].(string); parent != "" {
				if err := refuseTrashedParent(writeClient, parent, flags); err != nil {
					return err
				}
			}
			changes := itemsUpdateChanges(body)
			for i := range changes {
				switch changes[i].Field {
				case "tags_set":
					changes[i].Remove = currentData["tags"]
				case "collections_set":
					changes[i].Remove = currentData["collections"]
				}
			}
			expectedVersion := max(readVersion, 0)
			if suppliedVersion > 0 {
				expectedVersion = suppliedVersion
			}

			// version is the write precondition, not a field to write.
			delete(body, "version")
			ops := []mutation.Op{{
				ID:              "items.update",
				Key:             args[0],
				Kind:            "item_update",
				ExpectedVersion: expectedVersion,
				Changes:         changes,
				Apply: func() (string, any, error) {
					return patchWithVersionGuard(writeClient, path, body, expectedVersion)
				},
			}}
			env, runErr := runMutation(cmd.Context(), flags, "items.update", ops)
			if env.Mode == "preview" && !flags.quiet && wantsHumanTable(cmd.OutOrStdout(), flags) {
				for _, change := range changes {
					if change.Field == "tags_set" || change.Field == "collections_set" {
						fmt.Fprintln(cmd.OutOrStdout(), SanitizeForTerminal(fmt.Sprintf("%s: remove %v; replace with %v", change.Field, change.Remove, change.Add)))
					}
				}
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
	cmd.Flags().StringVar(&bodyTitle, "title", "", "Item title (an empty value clears it)")
	cmd.Flags().StringVar(&bodyAbstractNote, "abstract-note", "", "Abstract or summary (an empty value clears it)")
	cmd.Flags().StringVar(&bodyTags, "tags", "", "JSON array of {tag: string} objects that REPLACES the whole tag list; use items tags add/remove for individual tags")
	cmd.Flags().StringVar(&bodyCollections, "collections", "", "JSON array of collection keys that REPLACES all collection memberships; use items move for individual memberships")
	cmd.Flags().StringVar(&bodyExtra, "extra", "", "Extra notes field, also stores Better BibTeX citation key (an empty value clears it)")
	cmd.Flags().BoolVar(&stdinBody, "stdin", false, "Read request body as JSON from stdin")

	return cmd
}

// validateItemLists rejects values that the connector would silently ignore.
// Preserve the payload hashed for write-token replay: items new kept both
// tag forms verbatim, and items create trimmed only object tags.
func validateItemLists(body map[string]any, operation string) error {
	for _, field := range []string{"tags", "collections"} {
		if value, supplied := body[field]; supplied {
			if _, ok := value.([]any); !ok {
				return usageErr(fmt.Errorf("%s must be a JSON array; pass [] to clear the list", field))
			}
		}
	}
	collections, _ := body["collections"].([]any)
	for _, raw := range collections {
		if key, _ := raw.(string); strings.TrimSpace(key) == "" {
			return usageErr(fmt.Errorf("collections must contain non-empty collection keys"))
		}
	}
	tags, _ := body["tags"].([]any)
	for i, raw := range tags {
		tag, _ := raw.(map[string]any)
		name, ok := raw.(string)
		if !ok {
			name, ok = tag["tag"].(string)
			if !ok {
				return usageErr(fmt.Errorf("tags[%d] must be a string or an object with a string tag", i))
			}
		}
		name = trimTagName(name)
		if name == "" {
			return usageErr(fmt.Errorf("tag must not be blank"))
		}
		if tag != nil && operation != "items.new" {
			tag["tag"] = name
		} else if operation == "items.update" {
			tags[i] = name
		}
	}
	return nil
}

// itemsUpdateChanges derives one mutation.Change per field the update body
// actually sets, so runMutation can journal and mirror-replay each edit.
// tags/collections REPLACE the whole list rather than toggling membership, so
// they use the "_set" field names: Field:"tags" would let journal undo invert
// a full-list replace into a bogus per-tag removal, and mirror write-through
// would try to merge the slice as a single tag/collection name. version is a
// write precondition, not a user-visible change, so it is never emitted.
func itemsUpdateChanges(body map[string]any) []mutation.Change {
	keys := make([]string, 0, len(body))
	for k := range body {
		if k == "version" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	changes := make([]mutation.Change, 0, len(keys))
	for _, k := range keys {
		field := k
		switch k {
		case "tags":
			field = "tags_set"
		case "collections":
			field = "collections_set"
		}
		changes = append(changes, mutation.Change{Field: field, Add: body[k]})
	}
	return changes
}
