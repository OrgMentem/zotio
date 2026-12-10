// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"zotio/internal/client"
)

func snapshotLivePlane(base string) string {
	if isLocalZoteroAPI(base) {
		return snapshotPlaneDesktop
	}
	return snapshotPlaneWeb
}

func snapshotConfiguredLibrary(base, group string) string {
	if group != "" {
		library := "groups/" + group
		if snapshotLibraryPattern.MatchString(library) {
			return library
		}
		return ""
	}
	if kind, id, ok := baseURLLibraryPrefix(base); ok {
		library := kind + "/" + id
		if snapshotLibraryPattern.MatchString(library) && (kind == "groups" || !isLocalZoteroAPI(base)) {
			return library
		}
	}
	return ""
}

// Older checkpoints used a colon and could record the desktop alias users:0.
func checkpointSnapshotLibrary(source exportCheckpointSource) string {
	library := strings.Replace(source.Library, ":", "/", 1)
	if snapshotLibraryPattern.MatchString(library) {
		return library
	}
	return ""
}

func checkpointSnapshotPlane(source exportCheckpointSource) string {
	if source.ReadBase == snapshotPlaneMirror {
		return snapshotPlaneMirror
	}
	return snapshotLivePlane(source.ReadBase)
}

func describeSnapshotLibrary(library string) string {
	if library == "" {
		return "unknown library"
	}
	return library
}

func requireSnapshotLibrary(operation, expected, current string) error {
	if expected != "" && expected != current {
		return usageErr(fmt.Errorf("%s names library %s, but the selected target is %s", operation, expected, describeSnapshotLibrary(current)))
	}
	return nil
}

func requireSnapshotPlane(recorded, selected string) error {
	if recorded != selected {
		return usageErr(fmt.Errorf("cannot resume a snapshot from the %s plane on the %s plane", recorded, selected))
	}
	return nil
}

func checkSnapshotResourceLibrary(expected, observed string, rows []json.RawMessage, requireIdentity bool) error {
	if err := observeSnapshotLibrary(&observed, rows); err != nil {
		return err
	}
	if requireIdentity && (expected == "" || observed == "") {
		return fmt.Errorf("cannot prove that this resource belongs to the snapshot library")
	}
	if observed != "" && expected != "" {
		return requireSnapshotLibrary("resource", observed, expected)
	}
	return nil
}

// Only the envelope's library object can resolve a desktop users/0 alias.
// Older data and unsynced desktop libraries may lack a concrete identity.
func observeSnapshotLibrary(library *string, rows []json.RawMessage) error {
	for _, row := range rows {
		var env struct {
			Key     string `json:"key"`
			Library struct {
				Type string `json:"type"`
				ID   int64  `json:"id"`
			} `json:"library"`
		}
		if err := json.Unmarshal(row, &env); err != nil {
			return apiErr(fmt.Errorf("decoding snapshot library identity: %w", err))
		}
		if env.Library.ID == 0 {
			continue
		}
		id := env.Library.Type + "s/" + strconv.FormatInt(env.Library.ID, 10)
		if !snapshotLibraryPattern.MatchString(id) {
			return apiErr(fmt.Errorf("snapshot item %q has invalid library identity %q", env.Key, id))
		}
		if *library != "" && *library != id {
			return apiErr(fmt.Errorf("snapshot listing mixed libraries %s and %s (item %s)", *library, id, env.Key))
		}
		*library = id
	}
	return nil
}

type snapshotLiveSource struct {
	client     *client.Client
	flags      *rootFlags
	route      exportCheckpointSource
	configured string
	library    string
}

func newSnapshotLiveSource(flags *rootFlags) (*snapshotLiveSource, error) {
	c, err := flags.newClient()
	if err != nil {
		return nil, err
	}
	c.NoCache = true
	route := exportReadSource(c, flags.profileName)
	return &snapshotLiveSource{client: c, flags: flags, route: route, configured: snapshotConfiguredLibrary(route.ReadBase, flags.group)}, nil
}

func (s *snapshotLiveSource) selectedLibrary() string {
	if s.library != "" {
		return s.library
	}
	return s.configured
}

func (s *snapshotLiveSource) sourceVersion(raw string) *snapshotSource {
	return &snapshotSource{Plane: checkpointSnapshotPlane(s.route), Library: s.selectedLibrary(), LibraryVersion: snapshotReportedVersion(raw)}
}

func snapshotReportedVersion(raw string) int {
	version, err := strconv.Atoi(raw)
	if err != nil || version < 0 {
		return 0
	}
	return version
}

// probeLibrary reads one unscoped item and retains the same version evidence
// as a normal page. A missing version is evidence too once a walk starts.
func (s *snapshotLiveSource) probeLibrary(ctx context.Context, pinned *string) (library, version string, err error) {
	params := map[string]string{"start": "0", "limit": "1"}
	raw, version, err := s.client.GetWithHeaderContext(ctx, "/items", params, "Last-Modified-Version")
	if err != nil {
		return "", "", classifyAPIError(err, s.flags)
	}
	if err := requireSnapshotReadVersion("library identity probe", pinned, version); err != nil {
		return "", "", err
	}
	page, err := decodeListPage[json.RawMessage](raw, "snapshot library identity")
	if err != nil {
		return "", "", err
	}
	if err := observeSnapshotLibrary(&library, page); err != nil {
		return "", "", err
	}
	if library == "" {
		library = s.configured
	}
	return library, version, nil
}

func requireSnapshotReadVersion(read string, pinned *string, version string) error {
	if pinned != nil && version != *pinned {
		return preconditionErr(fmt.Errorf("the library changed during the snapshot read (%s Last-Modified-Version %s, expected %s); rerun", read, describeLibraryVersion(version), describeLibraryVersion(*pinned)))
	}
	return nil
}

func (s *snapshotLiveSource) walkItems(ctx context.Context, params map[string]string, pageSize, limit int, cp *exportCheckpoint, onPage func([]json.RawMessage, *exportCheckpoint) error) error {
	expected := checkpointSnapshotLibrary(cp.Source)
	return walkExportPages(ctx, s.client, s.flags, cp.Path, params, pageSize, limit, cp, nil, func(page []json.RawMessage, cursor *exportCheckpoint) error {
		if err := observeSnapshotLibrary(&s.library, page); err != nil {
			return err
		}
		if s.library != "" {
			if err := requireSnapshotLibrary("checkpoint", expected, s.library); err != nil {
				return err
			}
		}
		if cursor.Done && s.selectedLibrary() == "" && (cp.Path != "/items" || params["tag"] != "") {
			library, _, err := s.probeLibrary(ctx, &cursor.LibraryVersion)
			if err != nil {
				return err
			}
			s.library = library
		}
		cursor.Source.Library = s.selectedLibrary()
		return onPage(page, cursor)
	})
}

func snapshotOwnedResources(path string, params map[string]string) (collections, searches bool) {
	collection, _, _, _ := parseItemListPath(path)
	library := path == "/items" && params["tag"] == ""
	return library || collection != "", library
}

func snapshotCoverage(coverage, reason string) *snapshotResourceSection {
	return &snapshotResourceSection{Coverage: coverage, Reason: reason}
}

func (s *snapshotLiveSource) captureResources(ctx context.Context, path string, pageSize int, pinnedVersion *string, collections, searches bool) (*snapshotResources, error) {
	resources := &snapshotResources{}
	collection, _, _, _ := parseItemListPath(path)
	for _, read := range []struct {
		name    string
		want    bool
		section **snapshotResourceSection
	}{{"collections", collections, &resources.Collections}, {"searches", searches, &resources.Searches}} {
		if !read.want {
			*read.section = snapshotCoverage(snapshotCoverageOutOfScope, "not part of this snapshot scope")
			continue
		}
		var rows []json.RawMessage
		var cursor exportCheckpoint
		listPath := "/" + read.name
		err := walkExportPages(ctx, s.client, s.flags, listPath, nil, pageSize, 0, &cursor, pinnedVersion, func(page []json.RawMessage, _ *exportCheckpoint) error {
			rows = append(rows, page...)
			return nil
		})
		if err != nil {
			if cursor.NextStart == 0 && apiStatus(err) == http.StatusNotFound {
				*read.section = snapshotCoverage(snapshotCoverageUnavailable, "the live API does not provide "+listPath)
				continue
			}
			return nil, err
		}
		if err := checkSnapshotResourceLibrary(s.selectedLibrary(), "", rows, false); err != nil {
			*read.section = snapshotCoverage(snapshotCoverageUnavailable, err.Error())
			continue
		}
		branch := ""
		if read.name == "collections" {
			branch = collection
		}
		*read.section, err = completeSnapshotResource(read.name, rows, branch)
		if err != nil {
			return nil, err
		}
	}
	return resources, nil
}
