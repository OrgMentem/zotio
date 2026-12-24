// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Support resumable paginated snapshot exports.

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"zotio/internal/client"
)

type exportCheckpointSource struct {
	ReadBase string `json:"read_base"`
	Library  string `json:"library"`
	Profile  string `json:"profile,omitempty"`
}

type exportCheckpoint struct {
	Format    string                 `json:"format,omitempty"`
	DataBytes *int64                 `json:"data_bytes,omitempty"`
	Path      string                 `json:"path"`
	NextStart int                    `json:"next_start"`
	Fetched   int                    `json:"fetched"`
	Done      bool                   `json:"done"`
	Scope     string                 `json:"scope"`
	Source    exportCheckpointSource `json:"source"`
	// LibraryVersion is the Last-Modified-Version every page so far reported.
	// A resume refuses when the library has since moved, because the saved
	// offset no longer addresses the same records.
	LibraryVersion string `json:"library_version,omitempty"`
	// TotalResults pins the first reported count, even on a server that
	// omits Last-Modified-Version. Older checkpoints do not carry a count.
	TotalResults *int `json:"total_results,omitempty"`
}

func exportReadSource(c *client.Client, profile string) exportCheckpointSource {
	readBase := strings.TrimRight(c.Plane(), "/")
	if parsed, err := url.Parse(readBase); err == nil {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.Fragment = ""
		readBase = strings.TrimRight(parsed.String(), "/")
	}
	library := "unscoped"
	if kind, id, ok := baseURLLibraryPrefix(readBase); ok {
		library = kind + ":" + id
	}
	return exportCheckpointSource{
		ReadBase: readBase,
		Library:  library,
		Profile:  strings.TrimSpace(profile),
	}
}

func normalizedExportPageSize(pageSize int) int {
	if pageSize <= 0 || pageSize > 100 {
		return 100
	}
	return pageSize
}

func exportCheckpointScope(source exportCheckpointSource, path string, params map[string]string, pageSize, limit int) string {
	canonicalParams := make(map[string]string, len(params))
	for key, value := range params {
		canonicalParams[key] = value
	}
	payload, _ := json.Marshal(struct {
		Source   exportCheckpointSource `json:"source"`
		Path     string                 `json:"path"`
		Params   map[string]string      `json:"params"`
		PageSize int                    `json:"page_size"`
		Limit    int                    `json:"limit"`
	}{
		Source:   source,
		Path:     path,
		Params:   canonicalParams,
		PageSize: pageSize,
		Limit:    limit,
	})
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum)
}

func readExportCheckpoint(file string) (exportCheckpoint, bool) {
	cp, exists, err := readExportCheckpointStatus(file)
	if err != nil || !exists {
		return exportCheckpoint{}, false
	}
	return cp, true
}

// readExportCheckpointStatus distinguishes an absent checkpoint (fresh start)
// from a present-but-unreadable one (interrupted checkpoint write). Callers
// resuming an export must refuse the latter without touching the data file:
// collapsing both to "no checkpoint" silently truncates committed export data.
func readExportCheckpointStatus(file string) (exportCheckpoint, bool, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return exportCheckpoint{}, false, nil
		}
		return exportCheckpoint{}, true, err
	}
	var cp exportCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return exportCheckpoint{}, true, err
	}
	return cp, true, nil
}

// writeExportCheckpoint publishes the checkpoint via a synced temporary file
// plus rename. Truncating the checkpoint in place leaves a torn file when the
// process dies mid-write, and the data pages it describes are already on disk.
func writeExportCheckpoint(file string, cp exportCheckpoint) error {
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(file), ".zotio-checkpoint-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("setting permissions on temporary checkpoint: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("syncing temporary checkpoint: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temporary checkpoint: %w", err)
	}
	if err := os.Rename(tmpPath, file); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("publishing export checkpoint: %w", err)
	}
	return nil
}

func resumablePaginatedFetch(ctx context.Context, c *client.Client, path string, params map[string]string, pageSize, limit int, checkpointFile, profile string, onPage func(page []json.RawMessage) error, format string, committedBytes func() (int64, error)) (fetched int, err error) {
	pageSize = normalizedExportPageSize(pageSize)
	source := exportReadSource(c, profile)
	scope := exportCheckpointScope(source, path, params, pageSize, limit)
	cp := exportCheckpoint{Path: path, Scope: scope, Source: source, Format: format}
	if checkpointFile != "" {
		if saved, ok := readExportCheckpoint(checkpointFile); ok && !saved.Done {
			if saved.Path != path || saved.Source != source || saved.Scope != scope || checkpointFormat(saved) != format {
				return 0, fmt.Errorf("checkpoint scope does not match this export; remove the checkpoint or rerun without --resume")
			}
			cp = saved
			cp.Format = format
		}
	}
	err = walkExportPages(ctx, c, &rootFlags{}, path, params, pageSize, limit, &cp, nil, func(page []json.RawMessage, cursor *exportCheckpoint) error {
		if len(page) > 0 {
			if err := onPage(page); err != nil {
				return err
			}
		}
		return persistExportCursor(checkpointFile, cursor, committedBytes)
	})
	return cp.Fetched, err
}

func persistExportCursor(file string, cp *exportCheckpoint, committedBytes func() (int64, error)) error {
	if file == "" {
		return nil
	}
	if committedBytes != nil {
		offset, err := committedBytes()
		if err != nil {
			return err
		}
		cp.DataBytes = &offset
	}
	return writeExportCheckpoint(file, *cp)
}

// walkExportPages validates each page before the caller stages it. The
// caller owns checkpoint selection and decides whether to persist the cursor.
func walkExportPages(ctx context.Context, c *client.Client, flags *rootFlags, path string, params map[string]string, pageSize, limit int, cp *exportCheckpoint, pinnedVersion *string, visit func([]json.RawMessage, *exportCheckpoint) error) error {
	pageSize = normalizedExportPageSize(pageSize)
	versionPinned := cp.NextStart > 0
	if pinnedVersion != nil {
		versionPinned = true
		cp.LibraryVersion = *pinnedVersion
	}
	end := 0
	if limit > 0 {
		end = cp.NextStart + limit - cp.Fetched
	}
	read := newOffsetReadahead(ctx, c.Plane(), path, end, func(ctx context.Context, params map[string]string) livePage {
		data, headers, err := c.GetWithResponseHeadersContext(ctx, path, params)
		return livePageFromHeaders(data, headers, err)
	})
	defer read.close()
	listed := make(map[string]bool)
	for !cp.Done {
		if err := ctx.Err(); err != nil {
			return err
		}

		thisLimit := pageSize
		if limit > 0 {
			remaining := limit - cp.Fetched
			if remaining <= 0 {
				return nil
			}
			if remaining < thisLimit {
				thisLimit = remaining
			}
		}

		params2 := make(map[string]string, len(params)+2)
		for key, value := range params {
			params2[key] = value
		}
		start := cp.NextStart
		params2["start"] = strconv.Itoa(start)
		params2["limit"] = strconv.Itoa(thisLimit)

		resp := read.get(params2)
		data, headers, err := resp.body, resp.headers, resp.err
		if err != nil {
			return fmt.Errorf("fetching %s page at start %d: %w", path, start, classifyAPIError(err, flags))
		}

		// A null body is a malformed answer, never an empty page: json.Unmarshal
		// reads it as a nil slice, which would pass for the end of the library
		// and let a truncated traversal replace the previous snapshot. Only an
		// actual [] ends a traversal early.
		if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			return apiErr(fmt.Errorf("%s page at start %d returned JSON null instead of an array; refusing to treat it as the end of the library", path, start))
		}
		var page []json.RawMessage
		if err := json.Unmarshal(data, &page); err != nil {
			return apiErr(fmt.Errorf("decoding %s page at start %d: %w", path, start, err))
		}
		const remedy = "rerun without --resume to start over"
		if err := pinExportVersion(cp, &versionPinned, path, start, headers, remedy); err != nil {
			return err
		}
		if err := pinExportTotal(cp, path, start, headers, remedy); err != nil {
			return err
		}
		// A record listed twice means the offsets moved, so another one was
		// skipped. Tags carry no key.
		for _, item := range page {
			key := exportItemKey(item)
			if key == "" {
				continue
			}
			if listed[key] {
				return preconditionErr(fmt.Errorf("%s page at start %d repeats %s: the library changed during the export, or the server ignored start; %s", path, start, key, remedy))
			}
			listed[key] = true
		}
		next := start + len(page)
		capped := limit > 0 && cp.Fetched+len(page) >= limit
		done := len(page) < thisLimit
		if cp.TotalResults != nil {
			total := *cp.TotalResults
			if next > total || (len(page) == 0 && start < total) {
				return apiErr(fmt.Errorf("%s page at start %d disagrees with Total-Results %d", path, start, total))
			}
			done = next >= total
		}
		cp.Fetched += len(page)
		cp.NextStart = next
		cp.Done = done || capped
		if err := visit(page, cp); err != nil {
			return err
		}
	}

	return nil
}

// pinExportVersion holds one page of an offset walk to the library version the
// walk started at. Offsets are only stable while the library is: every page,
// and a resumed run, must report that version, or an edit that reorders the
// listing duplicates one record and drops another. Zotero 10's local API
// changes it with every local transaction; Zotero 7 to 9 report the synced
// library version, which a local edit leaves alone, so there a repeated key is
// the evidence that remains.
func pinExportVersion(cp *exportCheckpoint, pinned *bool, path string, start int, headers http.Header, remedy string) error {
	version := strings.TrimSpace(headers.Get("Last-Modified-Version"))
	if !*pinned {
		*pinned = true
		cp.LibraryVersion = version
		return nil
	}
	if version != cp.LibraryVersion {
		return preconditionErr(fmt.Errorf("the library changed during the export (%s Last-Modified-Version %s, then %s at start %d); %s", path, describeLibraryVersion(cp.LibraryVersion), describeLibraryVersion(version), start, remedy))
	}
	return nil
}

// pinExportTotal holds one page of a listing to the Total-Results its walk
// first reported, which is the only change evidence a server without library
// versions gives.
func pinExportTotal(cp *exportCheckpoint, path string, start int, headers http.Header, remedy string) error {
	n, present, err := parseTotalResults(headers.Get("Total-Results"))
	if err != nil {
		return apiErr(fmt.Errorf("%s page at start %d: %w", path, start, err))
	}
	if !present {
		return nil
	}
	if cp.TotalResults == nil {
		cp.TotalResults = &n
	} else if *cp.TotalResults != n {
		return preconditionErr(fmt.Errorf("the library changed during the export (Total-Results %d, then %d at start %d); %s", *cp.TotalResults, n, start, remedy))
	}
	return nil
}

func describeLibraryVersion(version string) string {
	if version == "" {
		return "unreported"
	}
	return version
}

func checkpointFormat(cp exportCheckpoint) string {
	if cp.Format == "" {
		return "jsonl"
	}
	return cp.Format
}
