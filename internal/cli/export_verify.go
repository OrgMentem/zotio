// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Verify export snapshot lockfiles against the current Zotero library.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

type exportVerifySummary struct {
	Added     int `json:"added"`
	Removed   int `json:"removed"`
	Changed   int `json:"changed"`
	Touched   int `json:"touched"`
	Unchanged int `json:"unchanged"`
}

type exportVerifyItem struct {
	Class                string `json:"class"`
	Key                  string `json:"key"`
	Title                string `json:"title,omitempty"`
	LockVersion          int    `json:"lock_version,omitempty"`
	CurrentVersion       int    `json:"current_version,omitempty"`
	LockContentSHA256    string `json:"lock_content_sha256,omitempty"`
	CurrentContentSHA256 string `json:"current_content_sha256,omitempty"`
}

type exportVerifyReport struct {
	Lockfile             string                 `json:"lockfile"`
	GeneratedAt          string                 `json:"generated_at"`
	Scope                string                 `json:"scope,omitempty"`
	AddedDetection       string                 `json:"added_detection"`
	AddedDetectionReason string                 `json:"added_detection_reason,omitempty"`
	Summary              exportVerifySummary    `json:"summary"`
	Items                []exportVerifyItem     `json:"items"`
	Resources            *exportVerifyResources `json:"resources,omitempty"`
}

func newExportSnapshotVerifyCmd(flags *rootFlags) *cobra.Command {
	var failOnDrift bool

	cmd := &cobra.Command{
		Use:   "verify <manifest.json>",
		Short: "Verify a snapshot manifest against the current library",
		Long: `Verify a snapshot manifest against the current Zotero library.

Use --data-source local to verify against the synced mirror without contacting
Zotero. Live verification does not require a mirror. Version 3 manifests must
match the selected library when they record its identity.

The report lists added, removed, and changed items and any verified collection
or saved search changes. It marks incomplete sections as not verified.
Version-only changes are reported as touched and do not fail --fail-on-drift.`,
		Example: `  zotio export snapshot verify backup.jsonl.manifest.json
  zotio export snapshot verify library.bib.manifest.json --fail-on-drift
  zotio export snapshot verify backup.jsonl.manifest.json --json`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			lockPath := args[0]
			lf, err := readExportLockfile(lockPath)
			if err != nil {
				return inputFileErr(err)
			}

			current, err := readSnapshotVerify(cmd, flags, lf)
			if err != nil {
				return err
			}

			// A mirror may have changed feeds since export. Its manifest
			// does not identify those feeds, so versions cannot prove churn.
			compareVersions := current.plane != snapshotPlaneMirror && (lf.SchemaVersion < 3 || lf.Source.Plane == current.plane)
			report, err := buildExportVerifyReport(lockPath, lf, current.items, current.added, current.reason, compareVersions)
			if err != nil {
				return err
			}
			if lf.SchemaVersion >= 3 {
				report.Resources, err = compareSnapshotResources(lf.Resources, current.resources, compareVersions)
				if err != nil {
					return err
				}
			}
			if err := renderExportVerifyReport(cmd.OutOrStdout(), report, flags); err != nil {
				return err
			}

			added, removed, changed := report.drift()
			if failOnDrift && added+removed+changed > 0 {
				return gateErr(fmt.Errorf("export snapshot drift detected: added=%d removed=%d changed=%d", added, removed, changed))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&failOnDrift, "fail-on-drift", false, "Exit 11 for added, removed, or changed items, collections, or searches (touched never fails)")
	return cmd
}

func resolveExportVerifyCurrentItems(ctx context.Context, live *snapshotLiveSource, lf exportLockfile, path string, params map[string]string) (snapshotVerificationRead, *string, error) {
	if path != "" {
		// The desktop API may answer a missing collection's item list with
		// the whole library. Do not read its members before proving it exists.
		if err := verifySnapshotCollection(ctx, live.client, live.flags, path); err != nil {
			if lf.SchemaVersion >= 3 && ExitCode(err) == 3 && !isNoEndpointError(err) {
				return snapshotVerificationRead{added: "resolved"}, nil, nil
			}
			return snapshotVerificationRead{}, nil, err
		}
	}
	if reason := snapshotRecordedKeysReason(lf, path); reason != "" {
		items, version, err := fetchExportVerifyRecordedItems(ctx, live, lf)
		return snapshotVerificationRead{items: items, added: "skipped", reason: reason}, version, err
	}
	items, version, err := fetchSnapshotItemsForVerify(ctx, live.client, path, params, live.flags)
	return snapshotVerificationRead{items: items, added: "resolved"}, version, err
}

func fetchExportVerifyRecordedItems(ctx context.Context, live *snapshotLiveSource, lf exportLockfile) ([]json.RawMessage, *string, error) {
	var version *string
	if lf.SchemaVersion >= 3 {
		// A single item's Last-Modified-Version is its own version, not the
		// library's, and a 404 has none. Pin the listing before reading the
		// keys and check it again after.
		library, pinned, err := live.probeLibrary(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
		live.library = library
		version = &pinned
	}
	items := make([]json.RawMessage, 0, len(lf.Items))
	for _, lockItem := range lf.Items {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(lockItem.Key) == "" {
			continue
		}
		path := "/items/" + url.PathEscape(lockItem.Key)
		raw, err := live.client.GetContext(ctx, path, nil)
		if err != nil {
			if apiStatus(err) == 404 && !isNoEndpointError(err) {
				continue
			}
			return nil, nil, fmt.Errorf("fetching item %s: %w", lockItem.Key, classifyAPIError(err, live.flags))
		}
		// Unlike a listing, a single read still serves a trashed item.
		// A malformed one is left for the report to refuse.
		if json.Valid(raw) && itemIsTrashed(raw) {
			continue
		}
		items = append(items, raw)
	}
	if version != nil {
		library, _, err := live.probeLibrary(ctx, version)
		if err != nil {
			return nil, nil, err
		}
		if err := requireSnapshotLibrary("recorded-key probe", live.library, library); err != nil {
			return nil, nil, err
		}
	}
	return items, version, nil
}

func fetchSnapshotItemsForVerify(ctx context.Context, c *client.Client, path string, params map[string]string, flags *rootFlags) ([]json.RawMessage, *string, error) {
	var items []json.RawMessage
	var cursor exportCheckpoint
	err := walkExportPages(ctx, c, flags, path, params, 100, 0, &cursor, nil, func(page []json.RawMessage, _ *exportCheckpoint) error {
		items = append(items, page...)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return items, &cursor.LibraryVersion, nil
}

func buildExportVerifyReport(lockPath string, lf exportLockfile, currentRaw []json.RawMessage, addedDetection, addedReason string, compareVersions bool) (exportVerifyReport, error) {
	currentLock, err := buildExportLockfile(lf.Scope, lf.Format, currentRaw)
	if err != nil {
		return exportVerifyReport{}, err
	}
	currentByKey := make(map[string]exportLockItem, len(currentLock.Items))
	for _, item := range currentLock.Items {
		currentByKey[item.Key] = item
	}
	lockByKey := make(map[string]exportLockItem, len(lf.Items))
	for _, item := range lf.Items {
		lockByKey[item.Key] = item
	}

	report := exportVerifyReport{
		Lockfile:             lockPath,
		GeneratedAt:          time.Now().UTC().Format(time.RFC3339),
		Scope:                lf.Scope,
		AddedDetection:       addedDetection,
		AddedDetectionReason: addedReason,
		Items:                make([]exportVerifyItem, 0, len(lf.Items)+len(currentLock.Items)),
	}

	for _, lockItem := range lf.Items {
		currentItem, ok := currentByKey[lockItem.Key]
		if !ok {
			report.Summary.Removed++
			report.Items = append(report.Items, exportVerifyItem{
				Class:             "removed",
				Key:               lockItem.Key,
				Title:             lockItem.Title,
				LockVersion:       lockItem.Version,
				LockContentSHA256: lockItem.ContentSHA256,
			})
			continue
		}

		item := exportVerifyItem{
			Key:                  lockItem.Key,
			Title:                currentTitle(currentItem, lockItem),
			LockVersion:          lockItem.Version,
			CurrentVersion:       currentItem.Version,
			LockContentSHA256:    lockItem.ContentSHA256,
			CurrentContentSHA256: currentItem.ContentSHA256,
		}
		switch {
		case lockItem.ContentSHA256 != currentItem.ContentSHA256:
			item.Class = "changed"
			report.Summary.Changed++
		case compareVersions && lockItem.Version != currentItem.Version:
			item.Class = "touched"
			report.Summary.Touched++
		default:
			item.Class = "unchanged"
			report.Summary.Unchanged++
		}
		report.Items = append(report.Items, item)
	}

	if addedDetection == "resolved" {
		for _, currentItem := range currentLock.Items {
			if _, ok := lockByKey[currentItem.Key]; ok {
				continue
			}
			report.Summary.Added++
			report.Items = append(report.Items, exportVerifyItem{
				Class:                "added",
				Key:                  currentItem.Key,
				Title:                currentItem.Title,
				CurrentVersion:       currentItem.Version,
				CurrentContentSHA256: currentItem.ContentSHA256,
			})
		}
	}

	sortExportVerifyItems(report.Items)
	return report, nil
}

func currentTitle(currentItem, lockItem exportLockItem) string {
	if currentItem.Title != "" {
		return currentItem.Title
	}
	return lockItem.Title
}

func sortExportVerifyItems(items []exportVerifyItem) {
	classRank := map[string]int{
		"changed":   0,
		"removed":   1,
		"added":     2,
		"touched":   3,
		"unchanged": 4,
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := classRank[items[i].Class], classRank[items[j].Class]
		if left != right {
			return left < right
		}
		return items[i].Key < items[j].Key
	})
}

func renderExportVerifyReport(w io.Writer, report exportVerifyReport, flags *rootFlags) error {
	if flags.asJSON || flags.csv || flags.compact || flags.selectFields != "" {
		return printJSONFiltered(w, report, flags)
	}
	if flags.quiet {
		return nil
	}
	return renderExportVerifyHuman(w, report)
}

func renderExportVerifyHuman(w io.Writer, report exportVerifyReport) error {
	if _, err := fmt.Fprintf(w, "Lockfile: %s\n", report.Lockfile); err != nil {
		return err
	}
	if report.Scope != "" {
		if _, err := fmt.Fprintf(w, "Scope: %s\n", report.Scope); err != nil {
			return err
		}
	}
	if report.AddedDetection == "skipped" && report.AddedDetectionReason != "" {
		if _, err := fmt.Fprintf(w, "Added detection: skipped (%s)\n", report.AddedDetectionReason); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Summary: added=%d removed=%d changed=%d touched=%d unchanged=%d\n", report.Summary.Added, report.Summary.Removed, report.Summary.Changed, report.Summary.Touched, report.Summary.Unchanged); err != nil {
		return err
	}

	if report.Resources != nil {
		for _, resource := range []struct {
			name string
			diff *exportVerifyResource
		}{{"Collections", report.Resources.Collections}, {"Saved searches", report.Resources.Searches}} {
			if resource.diff.Summary == nil {
				if _, err := fmt.Fprintf(w, "%s: not verified (%s)\n", resource.name, resource.diff.Reason); err != nil {
					return err
				}
				continue
			}
			s := resource.diff.Summary
			if _, err := fmt.Fprintf(w, "%s: added=%d removed=%d changed=%d\n", resource.name, s.Added, s.Removed, s.Changed); err != nil {
				return err
			}
			for _, object := range resource.diff.Objects {
				if object.Class == "touched" || object.Class == "unchanged" {
					continue
				}
				if _, err := fmt.Fprintf(w, "  - %s\t%s\n", object.Class, object.Key); err != nil {
					return err
				}
			}
		}
	}

	groups := []struct {
		Class string
		Label string
		Count int
	}{
		{Class: "changed", Label: "Changed", Count: report.Summary.Changed},
		{Class: "removed", Label: "Removed", Count: report.Summary.Removed},
		{Class: "added", Label: "Added", Count: report.Summary.Added},
		{Class: "touched", Label: "Touched", Count: report.Summary.Touched},
		{Class: "unchanged", Label: "Unchanged", Count: report.Summary.Unchanged},
	}
	for _, group := range groups {
		if _, err := fmt.Fprintf(w, "\n%s (%d)\n", group.Label, group.Count); err != nil {
			return err
		}
		for _, item := range report.Items {
			if item.Class != group.Class {
				continue
			}
			title := item.Title
			if title == "" {
				title = "(untitled)"
			}
			if _, err := fmt.Fprintf(w, "  - %s\t%s\n", item.Key, sanitizeForTerminal(title)); err != nil {
				return err
			}
		}
	}
	return nil
}
