// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

type exportVerifyResource struct {
	Status   string               `json:"status"`
	Coverage string               `json:"coverage"`
	Reason   string               `json:"reason,omitempty"`
	Summary  *exportVerifySummary `json:"summary,omitempty"`
	Objects  []exportVerifyItem   `json:"objects,omitempty"`
}

type exportVerifyResources struct {
	Collections *exportVerifyResource `json:"collections"`
	Searches    *exportVerifyResource `json:"searches"`
}

type snapshotVerificationRead struct {
	items         []json.RawMessage
	resources     *snapshotResources
	added, reason string
	plane         string
}

func readSnapshotVerify(cmd *cobra.Command, flags *rootFlags, lf exportLockfile) (snapshotVerificationRead, error) {
	ctx := cmd.Context()
	path, params, _, _ := snapshotScopePath(lf.Scope)
	if strings.TrimSpace(lf.Scope) == "" {
		path = ""
	}
	var expected string
	var collections, searches bool
	if lf.SchemaVersion >= 3 {
		if lf.Source != nil {
			expected = lf.Source.Library
		}
		if err := requireProvenSnapshotLibrary("version 3 manifest", expected); err != nil {
			return snapshotVerificationRead{}, err
		}
		if err := validateSnapshotTag(params["tag"]); err != nil {
			return snapshotVerificationRead{}, err
		}
		if lf.Resources != nil {
			collections = completeVerifySection(lf.Resources.Collections)
			searches = completeVerifySection(lf.Resources.Searches)
		}
	}
	if flags.dataSource != "local" {
		live, err := newSnapshotLiveSource(flags)
		if err != nil {
			return snapshotVerificationRead{}, err
		}
		result, err := readLiveSnapshotVerify(ctx, live, lf, path, params, collections, searches, expected)
		if err == nil || flags.dataSource == "live" || !snapshotFallbackEligible(err) {
			return result, err
		}
		ctx = context.WithoutCancel(ctx)
	}
	if err := validateSnapshotTag(params["tag"]); err != nil {
		return snapshotVerificationRead{}, err
	}
	var recorded map[string]bool
	added, reason := "resolved", ""
	if reason = snapshotRecordedKeysReason(lf, path); reason != "" {
		added = "skipped"
		recorded = make(map[string]bool, len(lf.Items))
		for _, item := range lf.Items {
			recorded[item.Key] = true
		}
	}
	collection, _, _, _ := parseItemListPath(path)
	mirror, err := readSnapshotMirror(ctx, flags, snapshotMirrorRead{
		path: path, params: params, recordedKeys: recorded, collections: collections || collection != "", searches: searches,
		requireCollections: collection != "", probeIdentity: expected != "",
	})
	if err != nil {
		return snapshotVerificationRead{}, err
	}
	if err := requireSnapshotLibrary("manifest", expected, mirror.source.Library); err != nil {
		return snapshotVerificationRead{}, err
	}
	if collection != "" && !snapshotResourceHasKey(mirror.resources.Collections, collection) {
		if lf.SchemaVersion < 3 {
			return snapshotVerificationRead{}, notFoundErr(fmt.Errorf("collection %s not found", collection))
		}
		mirror.items = nil // The deleted scope has no current members.
	}
	if flags.dataSource != "local" {
		announceSnapshotFallback(cmd, flags, mirror.source)
	}
	return snapshotVerificationRead{items: mirror.items, resources: mirror.resources, added: added, reason: reason, plane: snapshotPlaneMirror}, nil
}

func readLiveSnapshotVerify(ctx context.Context, live *snapshotLiveSource, lf exportLockfile, path string, params map[string]string, collections, searches bool, expected string) (snapshotVerificationRead, error) {
	result, version, err := resolveExportVerifyCurrentItems(ctx, live, lf, path, params)
	if err != nil {
		return snapshotVerificationRead{}, err
	}
	if expected != "" {
		if err := observeSnapshotLibrary(&live.library, result.items); err != nil {
			return snapshotVerificationRead{}, err
		}
		if live.library == "" {
			library, probedVersion, err := live.probeLibrary(ctx, version)
			if err != nil {
				return snapshotVerificationRead{}, err
			}
			live.library = library
			if version == nil {
				version = &probedVersion
			}
		}
		if err := requireSnapshotLibrary("manifest", expected, live.library); err != nil {
			return snapshotVerificationRead{}, err
		}
	}
	result.plane = checkpointSnapshotPlane(live.route)
	result.resources, err = live.captureResources(ctx, path, 100, version, collections, searches)
	return result, err
}

func snapshotRecordedKeysReason(lf exportLockfile, path string) string {
	if path == "" {
		return fmt.Sprintf("lockfile scope %q cannot be re-resolved; verified only the recorded keys", lf.Scope)
	}
	if lf.Truncated {
		return fmt.Sprintf("snapshot of scope %q was capped by --limit; verified only the recorded keys", lf.Scope)
	}
	return ""
}

func completeVerifySection(section *snapshotResourceSection) bool {
	return section != nil && section.Coverage == snapshotCoverageComplete
}

func compareSnapshotResources(baseline, current *snapshotResources, compareVersions bool) (*exportVerifyResources, error) {
	if baseline == nil {
		baseline = &snapshotResources{}
	}
	collections, err := compareSnapshotResource(baseline.Collections, current.Collections, compareVersions)
	if err != nil {
		return nil, fmt.Errorf("verifying collections: %w", err)
	}
	searches, err := compareSnapshotResource(baseline.Searches, current.Searches, compareVersions)
	if err != nil {
		return nil, fmt.Errorf("verifying saved searches: %w", err)
	}
	return &exportVerifyResources{Collections: collections, Searches: searches}, nil
}

func compareSnapshotResource(baseline, current *snapshotResourceSection, compareVersions bool) (*exportVerifyResource, error) {
	for _, section := range []*snapshotResourceSection{baseline, current} {
		if section == nil {
			return &exportVerifyResource{Status: "not_verified", Coverage: snapshotCoverageUnavailable, Reason: "the snapshot does not record this resource"}, nil
		}
		if section.Coverage != snapshotCoverageComplete {
			return &exportVerifyResource{Status: "not_verified", Coverage: section.Coverage, Reason: section.Reason}, nil
		}
	}
	lock, err := buildExportLockfile("", "", baseline.Objects)
	if err != nil {
		return nil, err
	}
	if lock.ContentSHA256 != baseline.SHA256 {
		return nil, usageErr(fmt.Errorf("manifest resource digest does not match its objects"))
	}
	diff, err := buildExportVerifyReport("", lock, current.Objects, "resolved", "", compareVersions)
	if err != nil {
		return nil, err
	}
	return &exportVerifyResource{Status: "verified", Coverage: snapshotCoverageComplete, Summary: &diff.Summary, Objects: diff.Items}, nil
}

func (r *exportVerifyReport) drift() (added, removed, changed int) {
	added, removed, changed = r.Summary.Added, r.Summary.Removed, r.Summary.Changed
	if r.Resources != nil {
		for _, resource := range []*exportVerifyResource{r.Resources.Collections, r.Resources.Searches} {
			if s := resource.Summary; s != nil {
				added, removed, changed = added+s.Added, removed+s.Removed, changed+s.Changed
			}
		}
	}
	return added, removed, changed
}
