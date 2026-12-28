// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

type snapshotRequest struct {
	path, scope, format string
	params              map[string]string
	pageSize, limit     int
}

func (r snapshotRequest) cursor(route exportCheckpointSource) exportCheckpoint {
	cp := exportCheckpoint{
		Format: r.format,
		Path:   r.path,
		Scope:  exportCheckpointScope(route, r.path, r.params, normalizedExportPageSize(r.pageSize), r.limit),
		Source: route,
	}
	// The scope hash retains the old request fingerprint. The checkpoint's
	// library field instead records the identity observed in API envelopes.
	cp.Source.Library = ""
	return cp
}

func snapshotResumeCheckpoint(file string, resume bool) (*exportCheckpoint, error) {
	if !resume {
		return nil, nil
	}
	cp, exists, err := readExportCheckpointStatus(file)
	if err != nil {
		return nil, fmt.Errorf("export checkpoint %q is corrupt: %w; remove it or rerun without --resume (existing output left intact)", file, err)
	}
	if !exists {
		return nil, nil
	}
	return &cp, nil
}

func usesSnapshotMirror(flags *rootFlags, recordedPlane string) bool {
	return flags.dataSource == "local" || (flags.dataSource != "live" && recordedPlane == snapshotPlaneMirror)
}

func mirrorSnapshotRoute(flags *rootFlags) exportCheckpointSource {
	return exportCheckpointSource{ReadBase: snapshotPlaneMirror, Profile: strings.TrimSpace(flags.profileName)}
}

// Version 2 wrote the configured route as kind:id, or "unscoped". Keep
// that older route-only check for its checkpoints, not for version 3's
// canonical library paths or empty (unproven) identity.
func legacyV2SnapshotCheckpoint(cp *exportCheckpoint) bool {
	kind, _, ok := strings.Cut(cp.Source.Library, ":")
	return cp.Source.Library == "unscoped" || (ok && (kind == "users" || kind == "groups"))
}

func requireProvenSnapshotLibrary(artifact, library string) error {
	if library == "" {
		return usageErr(fmt.Errorf("%s has no proven library identity; start a new snapshot against a known library", artifact))
	}
	return nil
}

func matchSnapshotCursor(r snapshotRequest, cp *exportCheckpoint, route exportCheckpointSource, configured string) error {
	if cp == nil {
		return nil
	}
	if err := requireSnapshotPlane(checkpointSnapshotPlane(cp.Source), checkpointSnapshotPlane(route)); err != nil {
		return err
	}
	if !legacyV2SnapshotCheckpoint(cp) {
		if err := requireProvenSnapshotLibrary("snapshot checkpoint", checkpointSnapshotLibrary(cp.Source)); err != nil {
			return err
		}
	}
	if cp.Source.ReadBase != route.ReadBase {
		if err := requireSnapshotLibrary("checkpoint scope does not match this export: checkpoint", checkpointSnapshotLibrary(cp.Source), configured); err != nil {
			return err
		}
		return usageErr(fmt.Errorf("checkpoint scope does not match this export: read base %q, selected %q; rerun without --resume", cp.Source.ReadBase, route.ReadBase))
	}
	want := r.cursor(route)
	if cp.Path != want.Path || cp.Source.Profile != route.Profile || cp.Scope != want.Scope || checkpointFormat(*cp) != r.format {
		return usageErr(fmt.Errorf("checkpoint scope does not match this export; remove the checkpoint or rerun without --resume"))
	}
	return nil
}

func (s *snapshotLiveSource) checkResume(ctx context.Context, r snapshotRequest, cp *exportCheckpoint) error {
	if err := matchSnapshotCursor(r, cp, s.route, s.configured); err != nil {
		return err
	}
	if cp != nil {
		if expected := checkpointSnapshotLibrary(cp.Source); expected != "" {
			actual, _, err := s.probeLibrary(ctx, nil)
			if err != nil {
				return err
			}
			if err := requireSnapshotLibrary("checkpoint", expected, actual); err != nil {
				return err
			}
			s.library = actual
		}
	}
	return nil
}

func checkPendingSnapshotTarget(ctx context.Context, flags *rootFlags, r snapshotRequest, lf exportLockfile, cp *exportCheckpoint) error {
	var recordedPlane, recordedLibrary string
	if lf.Source != nil {
		recordedPlane, recordedLibrary = lf.Source.Plane, lf.Source.Library
	}
	if lf.SchemaVersion >= 3 {
		if err := requireProvenSnapshotLibrary("version 3 manifest", recordedLibrary); err != nil {
			return err
		}
	}
	if cp != nil {
		plane, library := checkpointSnapshotPlane(cp.Source), checkpointSnapshotLibrary(cp.Source)
		if recordedPlane != "" {
			if err := requireSnapshotPlane(recordedPlane, plane); err != nil {
				return err
			}
		} else {
			recordedPlane = plane
		}
		if recordedLibrary != "" && library != "" {
			if err := requireSnapshotLibrary("staged manifest", recordedLibrary, library); err != nil {
				return err
			}
		} else if recordedLibrary == "" {
			recordedLibrary = library
		}
	}
	if recordedPlane == "" {
		return nil // A version 2 staged manifest without a checkpoint has no identity.
	}
	if usesSnapshotMirror(flags, recordedPlane) {
		if err := requireSnapshotPlane(recordedPlane, snapshotPlaneMirror); err != nil {
			return err
		}
		if err := matchSnapshotCursor(r, cp, mirrorSnapshotRoute(flags), ""); err != nil {
			return err
		}
		if recordedLibrary == "" {
			return nil
		}
		mirror, err := readSnapshotMirror(ctx, flags, snapshotMirrorRead{path: "/items", limit: 1, probeIdentity: true})
		if err != nil {
			return err
		}
		return requireSnapshotLibrary("staged manifest", recordedLibrary, mirror.source.Library)
	}
	live, err := newSnapshotLiveSource(flags)
	if err != nil {
		return err
	}
	if err := requireSnapshotPlane(recordedPlane, checkpointSnapshotPlane(live.route)); err != nil {
		return err
	}
	if err := matchSnapshotCursor(r, cp, live.route, live.configured); err != nil {
		return err
	}
	if recordedLibrary == "" {
		return nil
	}
	actual, _, err := live.probeLibrary(ctx, nil)
	if err != nil {
		return err
	}
	return requireSnapshotLibrary("staged manifest", recordedLibrary, actual)
}

// snapshotJSONLStage opens the data file only after a page passes validation.
// Before that, an unreachable live route can fall back without deleting or
// truncating any staged data. A resume never changes its recorded route.
type snapshotJSONLStage struct {
	partial string
	resume  *exportCheckpoint
	file    *os.File
	writer  *bufio.Writer
}

func (s *snapshotJSONLStage) open() error {
	if s.file != nil {
		return nil
	}
	var offset int64
	openFlags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if s.resume != nil {
		var err error
		offset, err = checkpointJSONLOffset(s.partial, *s.resume)
		if err != nil {
			return fmt.Errorf("resuming JSONL snapshot: %w; rerun without --resume to start over", err)
		}
		openFlags = os.O_WRONLY | os.O_APPEND
	}
	f, err := openSnapshotStagingFile(s.partial, openFlags)
	if err != nil {
		return fmt.Errorf("opening output: %w", err)
	}
	if s.resume != nil {
		if err := f.Truncate(offset); err != nil {
			_ = f.Close()
			return fmt.Errorf("truncating uncommitted JSONL data: %w", err)
		}
	}
	s.file, s.writer = f, bufio.NewWriter(f)
	return nil
}

func (s *snapshotJSONLStage) append(page []json.RawMessage) error {
	if err := s.open(); err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, item := range page {
		buf.Reset()
		if err := json.Compact(&buf, item); err != nil {
			return err
		}
		if _, err := s.writer.Write(buf.Bytes()); err != nil {
			return err
		}
		if err := s.writer.WriteByte('\n'); err != nil {
			return err
		}
	}
	// The synced checkpoint must never get ahead of the data it names.
	if err := s.writer.Flush(); err != nil {
		return err
	}
	return s.file.Sync()
}

func (s *snapshotJSONLStage) close() error {
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}

func (s *snapshotJSONLStage) offset() (int64, error) { return s.file.Seek(0, io.SeekCurrent) }

func captureLiveSnapshotJSONL(ctx context.Context, r snapshotRequest, live *snapshotLiveSource, saved *exportCheckpoint, partial, checkpoint string) (exportLockfile, bool, error) {
	if err := live.checkResume(ctx, r, saved); err != nil {
		return exportLockfile{}, false, err
	}
	if err := verifySnapshotCollection(ctx, live.client, live.flags, r.path); err != nil {
		return exportLockfile{}, false, err
	}
	cp := r.cursor(live.route)
	if saved != nil {
		cp = *saved
	}
	stage := snapshotJSONLStage{partial: partial, resume: saved}
	err := live.walkItems(ctx, r.params, r.pageSize, r.limit, &cp, func(page []json.RawMessage, cursor *exportCheckpoint) error {
		// Once the data file opens, this attempt cannot fall back. The
		// previous cursor is no longer usable when a fresh run truncates it.
		if stage.file == nil && saved == nil {
			_ = os.Remove(checkpoint)
		}
		if err := stage.append(page); err != nil {
			return err
		}
		return persistExportCursor(checkpoint, cursor, stage.offset)
	})
	if err == nil {
		err = stage.open() // A completed checkpoint still has a committed prefix.
	}
	closeErr := stage.close()
	if err != nil {
		return exportLockfile{}, stage.file != nil, err
	}
	if closeErr != nil {
		return exportLockfile{}, true, closeErr
	}
	items, err := readJSONLItems(partial)
	if err != nil {
		return exportLockfile{}, true, err
	}
	if len(items) != cp.Fetched {
		return exportLockfile{}, true, preconditionErr(fmt.Errorf("snapshot contains %d items but the checkpoint records %d; rerun without --resume", len(items), cp.Fetched))
	}
	if saved != nil {
		if err := observeSnapshotLibrary(&live.library, items); err != nil {
			return exportLockfile{}, true, err
		}
	}
	lf, err := buildExportLockfile(r.scope, r.format, items)
	if err != nil {
		return exportLockfile{}, true, err
	}
	lf.Source = live.sourceVersion(cp.LibraryVersion)
	collections, searches := snapshotOwnedResources(r.path, r.params)
	lf.Resources, err = live.captureResources(ctx, r.path, r.pageSize, &cp.LibraryVersion, collections, searches)
	if err != nil {
		return exportLockfile{}, true, err
	}
	key, _, _, _ := parseItemListPath(r.path)
	if key != "" && lf.Resources.Collections.Coverage == snapshotCoverageComplete && !snapshotResourceHasKey(lf.Resources.Collections, key) {
		return exportLockfile{}, true, preconditionErr(fmt.Errorf("collection %s disappeared during the snapshot; rerun without --resume", key))
	}
	return lf, true, nil
}

func captureMirrorSnapshotJSONL(ctx context.Context, flags *rootFlags, r snapshotRequest, saved *exportCheckpoint, partial, checkpoint string) (exportLockfile, error) {
	route := mirrorSnapshotRoute(flags)
	if err := matchSnapshotCursor(r, saved, route, ""); err != nil {
		return exportLockfile{}, err
	}
	collections, searches := snapshotOwnedResources(r.path, r.params)
	key, _, _, _ := parseItemListPath(r.path)
	mirror, err := readSnapshotMirror(ctx, flags, snapshotMirrorRead{
		path: r.path, params: r.params, limit: r.limit, collections: collections, searches: searches,
		requireCollections: key != "", probeIdentity: saved != nil,
	})
	if err != nil {
		return exportLockfile{}, err
	}
	if saved != nil {
		if err := requireSnapshotLibrary("checkpoint", checkpointSnapshotLibrary(saved.Source), mirror.source.Library); err != nil {
			return exportLockfile{}, err
		}
	}
	if key != "" && !snapshotResourceHasKey(mirror.resources.Collections, key) {
		return exportLockfile{}, notFoundErr(fmt.Errorf("collection %s not found", key))
	}
	lf, err := buildExportLockfile(r.scope, r.format, mirror.items)
	if err != nil {
		return exportLockfile{}, err
	}
	lf.Source, lf.Resources = mirror.source, mirror.resources
	cp := r.cursor(route)
	cp.Source.Library = lf.Source.Library
	// A mirror capture is one SQL read; restart it as a unit on resume.
	// Pin the route before touching staged data so a crash cannot switch it.
	if err := writeExportCheckpoint(checkpoint, cp); err != nil {
		return exportLockfile{}, err
	}
	stage := snapshotJSONLStage{partial: partial}
	writeErr := stage.append(mirror.items)
	var checkpointErr error
	if writeErr == nil {
		cp.NextStart, cp.Fetched, cp.Done = lf.Count, lf.Count, true
		checkpointErr = persistExportCursor(checkpoint, &cp, stage.offset)
	}
	closeErr := stage.close()
	for _, err := range []error{writeErr, checkpointErr, closeErr} {
		if err != nil {
			return exportLockfile{}, err
		}
	}
	return lf, nil
}

func snapshotFallbackEligible(err error) bool { return isNetworkError(err) || isNoEndpointError(err) }

func announceSnapshotFallback(cmd *cobra.Command, flags *rootFlags, source *snapshotSource) {
	if !flags.quiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: Zotero API unreachable; using the local mirror for the snapshot (synced at %s)\n", source.SyncedAt)
	}
}
