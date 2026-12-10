// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The snapshot archive contract shared by `export snapshot` (the writer) and
// `import snapshot` (the reader). An archive is two files: <output>, one item
// envelope per line, and <output>.manifest.json, the exportLockfile below.
//
// Schema version 3 adds two optional manifest blocks to the version 2 item
// lock. A version 2 reader ignores them, and a version 2 manifest decodes with
// both nil, so neither direction breaks.

package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// Snapshot source planes: where the archived objects were read from.
const (
	snapshotPlaneWeb     = "web"     // api.zotero.org
	snapshotPlaneDesktop = "desktop" // Zotero desktop local API
	snapshotPlaneMirror  = "mirror"  // the synced SQLite store
)

// Coverage states for a non-item resource section.
const (
	// snapshotCoverageComplete: every object of the resource that the
	// snapshot's scope owns is in Objects (possibly none).
	snapshotCoverageComplete = "complete"
	// snapshotCoverageOutOfScope: the scope does not own this resource (a
	// tag scope owns no collections; only a library scope owns searches).
	snapshotCoverageOutOfScope = "out_of_scope"
	// snapshotCoverageUnavailable: the scope owns the resource but the source
	// could not supply it; Reason says why. Never read this as "none exist".
	snapshotCoverageUnavailable = "unavailable"
)

// snapshotSource records which library a snapshot describes and how it was
// read. `import snapshot` compares Library with its target to tell a restore
// into the same library from a copy into another one, and `export snapshot
// verify` and `--resume` refuse a manifest that names a different library.
type snapshotSource struct {
	// Plane is one of the snapshotPlane* values.
	Plane string `json:"plane"`
	// Library is the canonical library path, "users/<id>" or "groups/<id>",
	// with the real numeric ID (never the desktop alias "users/0"). Empty when
	// the source could not prove it; a reader must then treat the source
	// library as unknown rather than assume its own target.
	Library string `json:"library,omitempty"`
	// LibraryVersion is the library version every page of the read agreed
	// on, when the plane reports one. Versions are per plane and are not
	// comparable across planes.
	LibraryVersion int `json:"library_version,omitempty"`
	// SyncedAt is set on the mirror plane only: the RFC 3339 time of the
	// oldest completed sync among the archived resources, which bounds how
	// stale the archive is. Sync commits resources separately, so the
	// archive's items and collections can come from different passes.
	SyncedAt string `json:"synced_at,omitempty"`
}

// snapshotResources holds the non-item objects of a snapshot. A nil section
// means the writer predates that resource; a reader treats it as
// snapshotCoverageUnavailable.
type snapshotResources struct {
	Collections *snapshotResourceSection `json:"collections,omitempty"`
	Searches    *snapshotResourceSection `json:"searches,omitempty"`
}

// snapshotResourceSection is one resource's objects with the evidence a
// reader needs to trust them.
type snapshotResourceSection struct {
	// Coverage is one of the snapshotCoverage* values.
	Coverage string `json:"coverage"`
	// Reason explains a coverage other than complete.
	Reason string `json:"reason,omitempty"`
	// Count is len(Objects); it is written explicitly so that a truncated
	// file is detectable.
	Count int `json:"count"`
	// SHA256 is the hex digest over the sorted "key:content_sha256\n" lines
	// of Objects, the same recipe as exportLockfile.ContentSHA256, where each
	// object's content digest comes from exportItemContentSHA256.
	SHA256 string `json:"sha256,omitempty"`
	// Objects are the API envelopes as read ({"key","version","data",...}),
	// sorted by key.
	Objects []json.RawMessage `json:"objects,omitempty"`
}

// snapshotLibraryPattern is the canonical library path of snapshotSource.
var snapshotLibraryPattern = regexp.MustCompile(`^(users|groups)/[1-9][0-9]*$`)

// validateSnapshotBlocks reports a manifest whose schema version 3 blocks are
// malformed. It runs on every manifest read, so a truncated or hand-edited
// section is refused before any command trusts it. A version 2 manifest has no
// blocks and always passes.
func (lf exportLockfile) validateSnapshotBlocks() error {
	if s := lf.Source; s != nil {
		switch s.Plane {
		case snapshotPlaneWeb, snapshotPlaneDesktop, snapshotPlaneMirror:
		default:
			return fmt.Errorf("manifest source.plane %q is not one of %s, %s, %s", s.Plane, snapshotPlaneWeb, snapshotPlaneDesktop, snapshotPlaneMirror)
		}
		if s.Library != "" && !snapshotLibraryPattern.MatchString(s.Library) {
			return fmt.Errorf("manifest source.library %q is not users/<id> or groups/<id> with a real numeric ID", s.Library)
		}
	}
	if r := lf.Resources; r != nil {
		sections := []struct {
			name    string
			section *snapshotResourceSection
		}{{"collections", r.Collections}, {"searches", r.Searches}}
		for _, s := range sections {
			if s.section == nil {
				continue
			}
			switch s.section.Coverage {
			case snapshotCoverageComplete:
			case snapshotCoverageOutOfScope, snapshotCoverageUnavailable:
				if len(s.section.Objects) > 0 {
					return fmt.Errorf("manifest resources.%s has coverage %q but lists %d object(s)", s.name, s.section.Coverage, len(s.section.Objects))
				}
			default:
				return fmt.Errorf("manifest resources.%s.coverage %q is not one of %s, %s, %s", s.name, s.section.Coverage, snapshotCoverageComplete, snapshotCoverageOutOfScope, snapshotCoverageUnavailable)
			}
			if s.section.Count != len(s.section.Objects) {
				return fmt.Errorf("manifest resources.%s records count %d but lists %d object(s); the manifest is truncated or was edited", s.name, s.section.Count, len(s.section.Objects))
			}
		}
	}
	return nil
}
