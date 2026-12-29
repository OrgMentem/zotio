// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `export snapshot` walks every page of a structured item set, streams the
// requested format to a resumable data file, and records canonical item
// content in a manifest for drift detection.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
)

func newExportSnapshotCmd(flags *rootFlags) *cobra.Command {
	var outputFile string
	var pageSize int
	var limit int
	var resume bool
	var format string

	cmd := &cobra.Command{
		Use:   "snapshot [scope]",
		Short: "Reproducible, resumable paginated export with a content manifest",
		Long: `Export every page of a library, collection, or tag scope as JSONL, BibTeX,
RIS, or CSL-JSON. The manifest records item keys, versions, hashes, and the
source library when known. JSONL also records in-scope collections and saved
searches, or says when the source cannot provide them.

JSONL uses the synced mirror with --data-source local. In auto mode, it can
use the mirror if the live API is unreachable before it stages data.
BibTeX, RIS, and CSL-JSON need Zotero to render them.

Use library (default), collection:KEY, tag:NAME, or collection:KEY AND tag:NAME.
Collection scopes hold direct members and their direct children. Use a library
snapshot to include annotations nested under attachments.
Use --resume to continue on the same plane and library. Each output file is
published by rename, with the manifest published last.`,
		Example: `  zotio export snapshot --output backup.jsonl
  zotio export snapshot --format bibtex --output library.bib
  zotio export snapshot collection:ABCD2345 --format ris --output coll.ris
  zotio export snapshot "collection:ABCD2345 AND tag:to-read" --output subset.jsonl
  zotio export snapshot --format csljson --output library.json --resume`,
		Args:        cobra.MaximumNArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true", "mcp:writes-files": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			scopeArg := "library"
			if len(args) > 0 {
				scopeArg = args[0]
			}
			path, params, scopeLabel, err := snapshotScopePath(scopeArg)
			if err != nil {
				return err
			}
			if err := validateSnapshotTag(params["tag"]); err != nil {
				return err
			}
			switch format {
			case "jsonl", "bibtex", "ris", "csljson":
			default:
				return usageErr(fmt.Errorf("unknown snapshot format %q: use jsonl, bibtex, ris, or csljson", format))
			}
			if format != "jsonl" && flags.dataSource == "local" {
				if err := demoLiveRefusal("a " + format + " snapshot"); err != nil {
					return err
				}
				return usageErr(fmt.Errorf("%s snapshots need Zotero to render them; use --data-source live or --format jsonl", format))
			}
			if strings.TrimSpace(outputFile) == "" {
				return usageErr(fmt.Errorf("--output is required for export snapshot (it writes a data file and a .manifest.json sidecar)"))
			}
			if err := validateLimitFlag("--limit", limit); err != nil {
				return err
			}
			if pageSize < 1 || pageSize > 100 {
				return usageErr(fmt.Errorf("invalid --page-size %d: must be between 1 and 100", pageSize))
			}
			if flags.dryRun {
				return previewExportSnapshot(cmd, flags, outputFile, path, params, scopeLabel, pageSize, limit, resume, format)
			}

			output, err := canonicalOutputFilePath(outputFile)
			if err != nil {
				return usageErr(err)
			}
			lockPaths, err := outputLockPathsForCanonicalTargets(snapshotOutputTargets(output))
			if err != nil {
				return fmt.Errorf("resolving output path: %w", err)
			}
			return withPathWriterLocks(cmd, lockPaths, "export snapshot", func() error {
				return exportSnapshot(cmd, flags, output, outputFile, path, params, scopeLabel, pageSize, limit, resume, format)
			})
		},
	}
	cmd.Flags().StringVarP(&outputFile, "output", "o", "", "Output data file (required); the manifest is written to <output>.manifest.json")
	cmd.Flags().StringVar(&format, "format", "jsonl", "Snapshot format: jsonl, bibtex, ris, or csljson")
	cmd.Flags().IntVar(&pageSize, "page-size", 100, "Items per API page (1-100)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum items to export (0 = no limit)")
	cmd.Flags().BoolVar(&resume, "resume", false, "Resume an interrupted snapshot from its checkpoint sidecar")
	cmd.AddCommand(newExportSnapshotVerifyCmd(flags))
	return cmd
}

// snapshotOutputTargets includes files that recovery may rename or remove,
// even when the current format would not create them.
func snapshotOutputTargets(outputFile string) []string {
	checkpoint := snapshotCheckpointPath(outputFile)
	return []string{
		outputFile,
		snapshotManifestPath(outputFile),
		snapshotPartialPath(outputFile),
		snapshotManifestPartialPath(outputFile),
		checkpoint,
		checkpoint + ".items.jsonl",
	}
}

func snapshotManifestPath(outputFile string) string {
	return outputFile + ".manifest.json"
}

func snapshotCheckpointPath(outputFile string) string {
	return outputFile + ".checkpoint.json"
}

// snapshotPartialPath is where a JSONL snapshot keeps its in-progress data. It
// is renamed over the output only when the run completes, so an interrupted run
// never truncates or replaces the previous snapshot, and --resume continues
// from this file.
func snapshotPartialPath(outputFile string) string {
	return outputFile + ".partial"
}

// verifySnapshotCollection confirms a collection-scoped snapshot names a
// collection that exists. The Zotero local API answers
// /collections/<missing>/items with the whole library, so the item listing
// alone cannot tell a typo from a real collection.
func verifySnapshotCollection(ctx context.Context, c *client.Client, flags *rootFlags, path string) error {
	rest, ok := strings.CutPrefix(path, "/collections/")
	if !ok {
		return nil
	}
	escaped, _, _ := strings.Cut(rest, "/")
	key, err := url.PathUnescape(escaped)
	if err != nil {
		return usageErr(fmt.Errorf("invalid collection key %q: %w", escaped, err))
	}
	if _, err := c.GetWithHeadersContext(ctx, "/collections/"+escaped, nil, nil); err != nil {
		if apiStatus(err) == 404 && !isNoEndpointError(err) {
			return notFoundErr(fmt.Errorf("collection %s not found", key))
		}
		return classifyAPIError(err, flags)
	}
	return nil
}

// snapshotReplacedPaths refuses an output or manifest path that cannot be
// published over (symlink, directory, device) before any fetch, and returns
// the existing regular files this run replaces.
func snapshotReplacedPaths(paths ...string) ([]string, error) {
	replaced := []string{}
	for _, p := range paths {
		exists, err := checkAtomicOutputTarget(p)
		if err != nil {
			return nil, err
		}
		if exists {
			replaced = append(replaced, p)
		}
	}
	return replaced, nil
}

// checkSnapshotTargets refuses unpublishable output and staging paths, and
// returns the published files a run would replace. The run and --dry-run share
// it, so a preview never promises what the run refuses.
func checkSnapshotTargets(outputFile string) ([]string, error) {
	replaced, err := snapshotReplacedPaths(outputFile, snapshotManifestPath(outputFile))
	if err != nil {
		return nil, err
	}
	for _, staging := range []string{snapshotPartialPath(outputFile), snapshotManifestPartialPath(outputFile)} {
		if err := checkSnapshotStagingFile(staging); err != nil {
			return nil, err
		}
	}
	return replaced, nil
}

// publishStagedFile renames a completed staging file over target.
func publishStagedFile(staged, target string) error {
	if _, err := checkAtomicOutputTarget(target); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("publishing %s: %w", target, err)
	}
	return nil
}

// snapshotManifestPartialPath is where a finished manifest waits for commit.
func snapshotManifestPartialPath(outputFile string) string {
	return snapshotManifestPath(outputFile) + ".partial"
}

// checkSnapshotStagingFile refuses a staging path that exists as anything but a
// regular file. A symlink there would send the snapshot's bytes (or a
// truncation) to whatever it points at.
func checkSnapshotStagingFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspecting staging file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to use staging file %s: it is not a regular file (mode %s); remove it and rerun", path, info.Mode())
	}
	return nil
}

// openSnapshotStagingFile opens a staging file owner-only without following a
// symlink, and confirms the opened file is a regular file. The Lstat check
// alone leaves a window between check and open; O_NOFOLLOW closes it where the
// platform has it.
func openSnapshotStagingFile(path string, flag int) (*os.File, error) {
	if err := checkSnapshotStagingFile(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, flag|noFollowOpenFlag, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("refusing to use staging file %s: it is not a regular file (mode %s)", path, info.Mode())
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// stageSnapshotManifest writes the finished manifest to its .partial path
// atomically, so a manifest .partial that exists is always complete.
func stageSnapshotManifest(outputFile string, lf exportLockfile) error {
	if err := withAtomicOutputFile(snapshotManifestPartialPath(outputFile), exportOutputFileMode, func(w io.Writer) error {
		return writeExportLockfile(w, lf)
	}); err != nil {
		return fmt.Errorf("staging manifest: %w", err)
	}
	return nil
}

// snapshotBetweenRenames is a test seam: it runs after the data file is
// published and before the manifest is, the window a crash can land in.
var snapshotBetweenRenames func() error

// commitSnapshot publishes one fully staged generation: the data file, then the
// manifest. Both .partial files stay in place until their own rename, so an
// interruption between the renames leaves a manifest .partial that
// recoverPendingSnapshot finishes.
func commitSnapshot(outputFile string) error {
	dataPartial := snapshotPartialPath(outputFile)
	if _, err := os.Lstat(dataPartial); err == nil {
		if err := publishStagedFile(dataPartial, outputFile); err != nil {
			return err
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		// Data already published by an interrupted run; it must be there.
		if _, statErr := os.Lstat(outputFile); statErr != nil {
			return fmt.Errorf("staged snapshot data %s is missing and %s does not exist: %w", dataPartial, outputFile, statErr)
		}
	} else {
		return fmt.Errorf("inspecting %s: %w", dataPartial, err)
	}
	if snapshotBetweenRenames != nil {
		if err := snapshotBetweenRenames(); err != nil {
			return err
		}
	}
	return publishStagedFile(snapshotManifestPartialPath(outputFile), snapshotManifestPath(outputFile))
}

// recoverPendingSnapshot handles a manifest .partial left by a run that died
// after staging a generation. Without --resume, a fresh run could leave newly
// published data beside an older manifest, so refuse before changing files.
func recoverPendingSnapshot(cmd *cobra.Command, flags *rootFlags, outputFile, displayOutput, checkpointFile string, r snapshotRequest, resume, preview bool) (bool, error) {
	manifestPartial := snapshotManifestPartialPath(outputFile)
	if _, err := os.Lstat(manifestPartial); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return true, fmt.Errorf("inspecting %s: %w", manifestPartial, err)
	}
	if !resume {
		return true, preconditionErr(fmt.Errorf("an interrupted snapshot publication is pending (%s); run again with --resume to finish it, or remove %s and %s to discard it", manifestPartial, manifestPartial, snapshotPartialPath(outputFile)))
	}
	lf, err := readExportLockfile(manifestPartial)
	if err != nil {
		return true, fmt.Errorf("pending snapshot manifest %s is unreadable: %w; remove the .partial files and rerun without --resume", manifestPartial, err)
	}
	if lf.Scope != r.scope || lf.Format != r.format {
		return true, fmt.Errorf("pending snapshot publication is for scope %q format %q, not scope %q format %q; rerun with matching arguments or remove the .partial files", lf.Scope, lf.Format, r.scope, r.format)
	}
	cp, err := snapshotResumeCheckpoint(checkpointFile, true)
	if err != nil {
		return true, err
	}
	if err := checkPendingSnapshotTarget(cmd.Context(), flags, r, lf, cp); err != nil {
		return true, err
	}
	// The interruption may precede or follow the data rename. In either
	// case, prove the bytes still match before replacing either file.
	data := snapshotPartialPath(outputFile)
	if exists, err := checkAtomicOutputTarget(data); err != nil {
		return true, err
	} else if !exists {
		data = outputFile
	}
	pairErr := validateCompletedSnapshotPair(data, checkpointFile, lf, cp)
	legacyRIS := errors.Is(pairErr, errLegacyRISOutput)
	if pairErr != nil && !legacyRIS {
		return true, preconditionErr(fmt.Errorf("cannot publish the pending snapshot: %w", pairErr))
	}
	if preview {
		return true, nil
	}
	if legacyRIS {
		if err := rebuildLegacyRIS(outputFile, checkpointFile); err != nil {
			return true, fmt.Errorf("rendering the pending RIS snapshot again: %w", err)
		}
	}
	if err := commitSnapshot(outputFile); err != nil {
		return true, err
	}
	return true, finishSnapshotRecovery(cmd, flags, displayOutput, checkpointFile, lf)
}

func finishSnapshotRecovery(cmd *cobra.Command, flags *rootFlags, displayOutput, checkpointFile string, lf exportLockfile) error {
	sidecars := []string{checkpointFile}
	if lf.Format != "jsonl" {
		sidecars = append(sidecars, checkpointFile+".items.jsonl")
	}
	for _, sidecar := range sidecars {
		if err := os.Remove(sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing completed snapshot sidecar %s: %w", sidecar, err)
		}
	}
	return printChangeResult(cmd.OutOrStdout(), map[string]any{
		"scope":          lf.Scope,
		"output":         displayOutput,
		"manifest":       snapshotManifestPath(displayOutput),
		"count":          lf.Count,
		"content_sha256": lf.ContentSHA256,
		"recovered":      true,
	}, flags)
}

func exportSnapshot(cmd *cobra.Command, flags *rootFlags, outputFile, displayOutput, path string, params map[string]string, scopeLabel string, pageSize, limit int, resume bool, format string) error {
	checkpointFile := snapshotCheckpointPath(outputFile)
	replaced, err := checkSnapshotTargets(outputFile)
	if err != nil {
		return err
	}
	if format != "jsonl" {
		params["format"] = "json"
		params["include"] = "data," + format
	}
	r := snapshotRequest{path: path, scope: scopeLabel, format: format, params: params, pageSize: pageSize, limit: limit}
	if handled, err := recoverPendingSnapshot(cmd, flags, outputFile, displayOutput, checkpointFile, r, resume, false); handled {
		return err
	}
	saved, err := snapshotResumeCheckpoint(checkpointFile, resume)
	if err != nil {
		return err
	}
	completed, err := completedSnapshotManifest(cmd.Context(), flags, outputFile, checkpointFile, r, saved)
	if err != nil {
		return err
	}
	if completed != nil {
		return finishSnapshotRecovery(cmd, flags, displayOutput, checkpointFile, *completed)
	}
	var recordedPlane string
	if saved != nil {
		recordedPlane = checkpointSnapshotPlane(saved.Source)
	}
	for i, p := range replaced {
		replaced[i] = displayOutput + strings.TrimPrefix(p, outputFile)
	}
	partial := snapshotPartialPath(outputFile)
	var lf exportLockfile
	if usesSnapshotMirror(flags, recordedPlane) {
		lf, err = captureMirrorSnapshotJSONL(cmd.Context(), flags, r, saved, partial, checkpointFile)
	} else {
		live, clientErr := newSnapshotLiveSource(flags)
		if clientErr != nil {
			return clientErr
		}
		if format != "jsonl" {
			if err := live.checkResume(cmd.Context(), r, saved); err != nil {
				return err
			}
			if err := verifySnapshotCollection(cmd.Context(), live.client, flags, path); err != nil {
				return err
			}
			return exportTranslatorSnapshot(cmd, flags, live, outputFile, displayOutput, r, checkpointFile, saved, replaced)
		}
		var staged bool
		lf, staged, err = captureLiveSnapshotJSONL(cmd.Context(), r, live, saved, partial, checkpointFile)
		if err != nil && !staged && saved == nil && flags.dataSource != "live" && snapshotFallbackEligible(err) {
			liveErr := err
			lf, err = captureMirrorSnapshotJSONL(context.WithoutCancel(cmd.Context()), flags, r, nil, partial, checkpointFile)
			if err != nil {
				if ExitCode(err) == 3 {
					return err
				}
				return preconditionErr(fmt.Errorf("Zotero API unreachable and the local mirror cannot answer (%w). Run '%s' to enable offline access.\n\nOriginal error: %w", err, syncCommandFor("zotio sync"), liveErr))
			}
			announceSnapshotFallback(cmd, flags, lf.Source)
		}
	}
	if err != nil {
		return err
	}
	lf.Truncated = limit > 0 && lf.Count >= limit
	// Stage the manifest next to the staged data, then publish both as one
	// generation. Until commitSnapshot finishes, both stay as .partial files,
	// so a run that dies between the two renames can be completed by --resume
	// without refetching.
	if err := stageSnapshotManifest(outputFile, lf); err != nil {
		return err
	}
	if err := commitSnapshot(outputFile); err != nil {
		return err
	}
	_ = os.Remove(checkpointFile)

	return printChangeResult(cmd.OutOrStdout(), map[string]any{
		"scope":          scopeLabel,
		"output":         displayOutput,
		"manifest":       snapshotManifestPath(displayOutput),
		"fetched":        lf.Count,
		"count":          lf.Count,
		"content_sha256": lf.ContentSHA256,
		"replaced":       replaced,
	}, flags)
}

// previewExportSnapshot reports the output paths without editing the files.
// It validates an existing checkpoint or staged manifest before reporting
// that the run would resume it.
func previewExportSnapshot(cmd *cobra.Command, flags *rootFlags, outputFile, path string, params map[string]string, scopeLabel string, pageSize, limit int, resume bool, format string) error {
	checkpointFile := snapshotCheckpointPath(outputFile)
	manifestPath := snapshotManifestPath(outputFile)
	if format != "jsonl" {
		params["format"] = "json"
		params["include"] = "data," + format
	}
	r := snapshotRequest{path: path, scope: scopeLabel, format: format, params: params, pageSize: pageSize, limit: limit}
	wouldReplace, err := checkSnapshotTargets(outputFile)
	if err != nil {
		return err
	}
	if format != "jsonl" {
		if err := checkSnapshotStagingFile(checkpointFile + ".items.jsonl"); err != nil {
			return err
		}
	}
	pending, err := recoverPendingSnapshot(cmd, flags, outputFile, outputFile, checkpointFile, r, resume, true)
	if err != nil {
		return err
	}
	resumable := pending
	if !pending {
		saved, err := snapshotResumeCheckpoint(checkpointFile, resume)
		if err != nil {
			return err
		}
		if saved != nil {
			resumable = true
			completed, err := completedSnapshotManifest(cmd.Context(), flags, outputFile, checkpointFile, r, saved)
			if err != nil {
				return err
			}
			if completed != nil {
				saved = nil
			}
		}
		if saved != nil {
			if usesSnapshotMirror(flags, checkpointSnapshotPlane(saved.Source)) {
				if err := matchSnapshotCursor(r, saved, mirrorSnapshotRoute(flags), ""); err != nil {
					return err
				}
				collections, searches := snapshotOwnedResources(path, params)
				key, _, _, _ := parseItemListPath(path)
				mirror, err := readSnapshotMirror(cmd.Context(), flags, snapshotMirrorRead{
					path: path, params: params, limit: limit, collections: collections, searches: searches,
					requireCollections: key != "", probeIdentity: true,
				})
				if err != nil {
					return err
				}
				if err := requireSnapshotLibrary("checkpoint", checkpointSnapshotLibrary(saved.Source), mirror.source.Library); err != nil {
					return err
				}
			} else {
				live, err := newSnapshotLiveSource(flags)
				if err != nil {
					return err
				}
				if err := live.checkResume(cmd.Context(), r, saved); err != nil {
					return err
				}
			}
		}
	}
	// The run removes its checkpoint sidecars: at the start when it does not
	// resume, and on success either way. A fresh run also discards a stale
	// staging file.
	sidecars := []string{checkpointFile}
	if !resumable {
		sidecars = append(sidecars, snapshotPartialPath(outputFile))
	}
	if format != "jsonl" {
		sidecars = append(sidecars, checkpointFile+".items.jsonl")
	}
	wouldDelete, err := existingSnapshotPaths(sidecars...)
	if err != nil {
		return err
	}
	report, err := json.Marshal(map[string]any{
		"dry_run":       true,
		"scope":         scopeLabel,
		"format":        format,
		"output":        outputFile,
		"manifest":      manifestPath,
		"resume":        resumable,
		"would_replace": wouldReplace,
		"would_delete":  wouldDelete,
		// A manifest .partial means an earlier run died while publishing: --resume
		// finishes it, and a run without --resume is refused.
		"pending_publication": pending,
	})
	if err != nil {
		return err
	}
	return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(report), flags)
}

// existingSnapshotPaths returns the paths that exist, in order. Any stat error
// other than absence is returned so a preview never under-reports a target.
func existingSnapshotPaths(paths ...string) ([]string, error) {
	out := []string{}
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			out = append(out, p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("inspecting %q: %w", p, err)
		}
	}
	return out, nil
}

// canonicalOutputPath provides one lock identity for equivalent output paths.
// It resolves symlink components even when their final target does not exist.
func canonicalOutputPath(path string) (string, error) {
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) {
		// Abs cleans its argument. Resolve only the drive or working
		// directory here, before walking the uncleaned path.
		volume := filepath.VolumeName(path)
		dir, err := filepath.Abs(volume + ".")
		if err != nil {
			return "", err
		}
		path = outputPathFromDir(dir, strings.TrimPrefix(path, volume))
	}
	return resolveOutputSymlinks(path, 0)
}

// canonicalOutputFilePath resolves the parent but leaves the final directory
// entry alone. File publication replaces that entry, not a symlink's referent.
func canonicalOutputFilePath(path string) (string, error) {
	dir, base := filepath.Split(filepath.FromSlash(path))
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("output path %q must name a file", path)
	}
	parent, err := canonicalOutputPath(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, base), nil
}

func outputPathFromDir(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	sep := string(filepath.Separator)
	if strings.HasPrefix(path, sep) {
		return filepath.VolumeName(dir) + path
	}
	return strings.TrimSuffix(dir, sep) + sep + path
}

func resolveOutputSymlinks(path string, depth int) (string, error) {
	if depth >= 40 {
		return "", fmt.Errorf("resolving output path symlinks: too many links (possible cycle)")
	}
	sep := string(filepath.Separator)
	volume := filepath.VolumeName(path)
	current := volume + sep
	remaining := strings.TrimPrefix(path, volume)
	missing := 0
	for remaining != "" {
		var part string
		part, remaining, _ = strings.Cut(remaining, sep)
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			if missing > 0 {
				missing--
			}
			continue
		}
		parent := current
		current = filepath.Join(parent, part)
		if missing > 0 {
			missing++
			continue
		}
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			missing++
			continue
		}
		if err != nil {
			return "", fmt.Errorf("resolving output path %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if remaining != "" && !info.IsDir() {
				return "", fmt.Errorf("resolving output path %q: not a directory", current)
			}
			continue
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", fmt.Errorf("reading output symlink %q: %w", current, err)
		}
		target = outputPathFromDir(parent, filepath.FromSlash(target))
		return resolveOutputSymlinks(target+sep+remaining, depth+1)
	}
	return current, nil
}

// snapshotScopePath maps a snapshot scope to a Web API path + query params.
// The scope uses the shared --scope grammar; the Web API can serve library,
// collection:KEY, tag:NAME, and collection:KEY AND tag:NAME as one structured
// item request. Other arms (item, query, saved-search) have no single
// structured item endpoint and are refused. Structured item endpoints only
// (never the formatted-bibliography mode).
func snapshotScopePath(scopeArg string) (path string, params map[string]string, label string, err error) {
	expr := strings.TrimSpace(scopeArg)
	if expr == "" {
		expr = "library"
	}
	spec, err := parseScopeSpec(expr)
	if err != nil {
		return "", nil, "", err
	}
	if err := validateScopeKeys(spec); err != nil {
		return "", nil, "", err
	}
	unsupported := func() error {
		return usageErr(fmt.Errorf("unsupported snapshot scope %q; use library, collection:KEY, tag:NAME, or collection:KEY AND tag:NAME", scopeArg))
	}
	switch spec.Type {
	case "library":
		return "/items", map[string]string{}, "library", nil
	case "collection":
		return "/collections/" + url.PathEscape(spec.Value) + "/items", map[string]string{}, spec.expr(), nil
	case "tag":
		return "/items", map[string]string{"tag": spec.Value}, spec.expr(), nil
	case scopeTypeIntersection:
		var collection, tag string
		for _, arm := range spec.Arms {
			switch arm.Type {
			case "collection":
				if collection != "" {
					return "", nil, "", unsupported()
				}
				collection = arm.Value
			case "tag":
				if tag != "" {
					return "", nil, "", unsupported()
				}
				tag = arm.Value
			default:
				return "", nil, "", unsupported()
			}
		}
		if collection == "" || tag == "" {
			return "", nil, "", unsupported()
		}
		return "/collections/" + url.PathEscape(collection) + "/items", map[string]string{"tag": tag}, spec.expr(), nil
	default:
		return "", nil, "", unsupported()
	}
}

func validateSnapshotTag(tag string) error {
	if strings.HasPrefix(tag, "-") || strings.Contains(tag, "||") {
		return usageErr(fmt.Errorf("snapshot tag %q uses a search operator; use a literal tag without a leading '-' or '||'", tag))
	}
	return nil
}

// readJSONLItems reads a JSONL data file back into raw item objects, used to
// build the lockfile over the complete (possibly resumed) export.
func readJSONLItems(path string) ([]json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading export data: %w", err)
	}
	defer f.Close()
	items := make([]json.RawMessage, 0)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		items = append(items, append(json.RawMessage(nil), line...))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// A new checkpoint records the last committed byte. Older checkpoints carry
// only an item count, so locate that many complete JSONL lines before resume.
func checkpointJSONLOffset(path string, cp exportCheckpoint) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening checkpoint data: %w", err)
	}
	defer f.Close()
	size, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if cp.DataBytes != nil {
		if *cp.DataBytes < 0 || *cp.DataBytes > size.Size() {
			return 0, fmt.Errorf("checkpoint byte offset %d exceeds the data file (%d bytes)", *cp.DataBytes, size.Size())
		}
		return *cp.DataBytes, nil
	}
	reader := bufio.NewReader(f)
	var offset int64
	for i := range cp.Fetched {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return 0, fmt.Errorf("legacy checkpoint records %d items, but item %d has no complete line: %w", cp.Fetched, i+1, err)
		}
		if !json.Valid(bytes.TrimSpace(line)) {
			return 0, fmt.Errorf("legacy checkpoint item %d is not valid JSON", i+1)
		}
		offset += int64(len(line))
	}
	return offset, nil
}
