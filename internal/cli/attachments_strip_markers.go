// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// zotioWriteMarkerRE matches one fragment part that older zotio versions
// appended to a stored connector attachment's URL: "zotio-write-" and the
// 32-hex connector key of that save. Nothing else is a zotio marker.
var zotioWriteMarkerRE = regexp.MustCompile(`^zotio-write-[0-9a-f]{32}$`)

// stripZotioWriteMarkers returns rawURL without the zotio-write marker parts
// of its fragment, and whether it removed any. Every other fragment part stays
// byte for byte; a fragment left empty is dropped together with its "#".
func stripZotioWriteMarkers(rawURL string) (string, bool) {
	hash := strings.IndexByte(rawURL, '#')
	if hash < 0 {
		return rawURL, false
	}
	parts := strings.Split(rawURL[hash+1:], "&")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if !zotioWriteMarkerRE.MatchString(part) {
			kept = append(kept, part)
		}
	}
	if len(kept) == len(parts) {
		return rawURL, false
	}
	if len(kept) == 0 {
		return rawURL[:hash], true
	}
	return rawURL[:hash+1] + strings.Join(kept, "&"), true
}

// writeMarkerRepair is one attachment whose URL carries a zotio-write marker.
type writeMarkerRepair struct {
	Key     string
	URL     string
	Cleaned string
	version any
	// landed and revert record what apply wrote, from the write plane's live
	// URL, for the mirror and for journal undo.
	landed []mutation.Change
	revert []mutation.Change
}

func newAttachmentsStripWriteMarkersCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "strip-write-markers",
		Short: "Remove the zotio-write markers older zotio versions left in attachment URLs",
		Long: `Older zotio versions appended a "#zotio-write-<id>" marker to the URL of
each PDF that import apply stored through Zotero desktop. This command finds
every attachment whose URL still carries such a marker, including attachments
in the trash, and removes only that marker. Any other "#..." fragment of the
URL stays unchanged. The scan reads the library the change is written to, so a
desktop that has not synced yet cannot hide an attachment.

By default this previews the attachments it would change; apply with --yes.
Each change is journaled, so journal undo restores the old URL.`,
		Example: `  zotio attachments strip-write-markers
  zotio attachments strip-write-markers --yes`,
		Args: cobra.NoArgs,
		Annotations: map[string]string{
			"mcp:read-only": "false",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Scan the plane the PATCH lands on, uncached: the desktop lags
			// the Web API, so a desktop scan could miss marked attachments.
			scanClient, err := flags.newSelectionClient()
			if err != nil {
				var cliErr *cliError
				if errors.As(err, &cliErr) {
					return err
				}
				return classifyAPIError(err, flags)
			}
			// The scan must run under --dry-run too; only the PATCH is previewed.
			scanClient.DryRun = false
			attachments, err := fetchZoteroItems(scanClient, "/items", map[string]string{"itemType": "attachment", "includeTrashed": "1"}, 0)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			var writeClient apiMutator
			ops := writeMarkerRepairOps(cmd.Context(), writeMarkerRepairs(attachments), func() apiMutator { return writeClient })
			if resolveMutationMode(flags).Apply && len(ops) > 0 {
				c, err := flags.newWriteClient()
				if err != nil {
					return err
				}
				writeClient = c
			}
			env, runErr := runMutation(cmd.Context(), flags, "attachments strip-write-markers", ops)
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
}

// writeMarkerRepairs selects the attachments whose URL carries a marker.
func writeMarkerRepairs(attachments []map[string]any) []writeMarkerRepair {
	repairs := make([]writeMarkerRepair, 0)
	for _, item := range attachments {
		data := zoteroData(item)
		if data == nil {
			data = item
		}
		if stringFromMap(data, "itemType") != "attachment" {
			continue
		}
		rawURL := stringFromMap(data, "url")
		cleaned, ok := stripZotioWriteMarkers(rawURL)
		if !ok {
			continue
		}
		repairs = append(repairs, writeMarkerRepair{
			Key: zoteroString(item, "key"), URL: rawURL, Cleaned: cleaned,
			version: preprintCheckItemVersion(item),
		})
	}
	return repairs
}

func writeMarkerRepairOps(ctx context.Context, repairs []writeMarkerRepair, writeClient func() apiMutator) []mutation.Op {
	ops := make([]mutation.Op, 0, len(repairs))
	for i := range repairs {
		repair := &repairs[i]
		ops = append(ops, mutation.Op{
			ID:              "attachment_url_repair:" + repair.Key,
			Key:             repair.Key,
			Kind:            "attachment_url_repair",
			ExpectedVersion: mutationExpectedVersion(repair.version),
			Changes:         []mutation.Change{{Field: "url", Add: repair.Cleaned, Remove: repair.URL}},
			Apply: func() (string, any, error) {
				return applyWriteMarkerRepair(ctx, writeClient(), repair)
			},
			Effective: func() []mutation.Change { return repair.landed },
			Revert:    func() []mutation.Change { return repair.revert },
		})
	}
	return ops
}

// applyWriteMarkerRepair strips the marker from the write plane's live URL,
// not the planned one, and PATCHes under the version that same read returned,
// so an edit made after the scan conflicts instead of being overwritten.
func applyWriteMarkerRepair(ctx context.Context, c apiMutator, repair *writeMarkerRepair) (string, any, error) {
	if c == nil {
		err := errors.New("write client not initialized")
		return "failed", err.Error(), err
	}
	path := replacePathParam("/items/{itemKey}", "itemKey", repair.Key)
	reader, ok := c.(writePlaneReader)
	if !ok {
		err := fmt.Errorf("client for %s cannot read the write plane; refusing to write without an If-Unmodified-Since-Version precondition", path)
		return "failed", err.Error(), err
	}
	currentData, version, err := reader.GetFromWriteBaseWithVersionContext(ctx, path, nil)
	if err != nil {
		return classifyWriteError(err)
	}
	var current map[string]any
	if err := json.Unmarshal(currentData, &current); err != nil {
		err = fmt.Errorf("decoding write-plane item %s: %w", path, err)
		return "failed", err.Error(), err
	}
	live, _ := current["data"].(map[string]any)
	if live == nil {
		live = current
	}
	liveURL := stringFromMap(live, "url")
	cleaned, found := stripZotioWriteMarkers(liveURL)
	if !found {
		return "no_op", map[string]any{"reason": "no_write_marker"}, nil
	}
	snapshot := &enrichWriteSnapshotMutator{apiMutator: c, reader: reader, path: path, data: currentData, version: version, pending: true}
	status, detail, err := patchWithWritePlaneVersion(ctx, snapshot, path, map[string]any{"url": cleaned})
	if status == "applied" {
		repair.landed = []mutation.Change{{Field: "url", Add: cleaned, Remove: liveURL}}
		repair.revert = []mutation.Change{{Field: "url", Add: liveURL, Remove: cleaned}}
	}
	return status, detail, err
}
