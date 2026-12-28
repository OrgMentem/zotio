// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

// exportOutputFileMode is the mode an export artifact is published with: owner
// read/write only.
const exportOutputFileMode = 0o600

// exportFileResult reports an `export --output` run. Replaced says whether a
// file already at Output was replaced; under --dry-run it says whether one
// would be, and nothing was written.
type exportFileResult struct {
	Output   string `json:"output"`
	Format   string `json:"format"`
	Records  int    `json:"records"`
	Replaced bool   `json:"replaced"`
	DryRun   bool   `json:"dry_run,omitempty"`
}

func (r exportFileResult) message() string {
	switch {
	case r.DryRun && r.Replaced:
		return fmt.Sprintf("Dry run: would export %d records to %s, replacing the existing file; nothing was written", r.Records, r.Output)
	case r.DryRun:
		return fmt.Sprintf("Dry run: would export %d records to new file %s; nothing was written", r.Records, r.Output)
	case r.Replaced:
		return fmt.Sprintf("Exported %d records to %s (replaced the existing file)", r.Records, r.Output)
	default:
		return fmt.Sprintf("Exported %d records to %s", r.Records, r.Output)
	}
}

// writeJSONLRecord writes one record as a single compact JSON line. The local
// and live sources return pretty-printed records, so each one is compacted to
// keep the stream valid JSONL.
func writeJSONLRecord(writer io.Writer, record []byte) error {
	var buf bytes.Buffer
	if err := json.Compact(&buf, record); err != nil {
		return fmt.Errorf("compacting export record: %w", err)
	}
	buf.WriteByte('\n')
	_, err := writer.Write(buf.Bytes())
	return err
}

func writeExport(writer io.Writer, format string, data []byte, limit int) (int, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return 0, apiErr(fmt.Errorf("export returned JSON null instead of a resource"))
	}
	switch format {
	case "jsonl":
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			// A single object (for example an item fetched by key) is one record.
			if err := writeJSONLRecord(writer, data); err != nil {
				return 0, err
			}
			return 1, nil
		}
		count := 0
		for _, item := range items {
			if limit > 0 && count >= limit {
				break
			}
			if err := writeJSONLRecord(writer, item); err != nil {
				return count, err
			}
			count++
		}
		return count, nil
	default:
		// Keep numbers as written. A round trip through any rounds large
		// integers to the nearest float64 before the encoder sees them.
		enc := json.NewEncoder(writer)
		enc.SetIndent("", "  ")
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
			var items []json.RawMessage
			if err := json.Unmarshal(data, &items); err != nil {
				return 0, err
			}
			if limit > 0 && len(items) > limit {
				items = items[:limit]
			}
			if err := enc.Encode(items); err != nil {
				return 0, err
			}
			return len(items), nil
		}
		if err := enc.Encode(json.RawMessage(data)); err != nil {
			return 0, err
		}
		return 1, nil
	}
}

func newExportCmd(flags *rootFlags) *cobra.Command {
	var format string
	var outputFile string
	var limit int
	var noCache bool

	cmd := &cobra.Command{
		Use:   "export <resource> [id]",
		Short: "Export data to JSONL or JSON for backup, migration, or analysis",
		Long: `Export paginated API data to a local file. Output defaults to JSONL
(one JSON object per line, streaming-friendly); JSON output is available for
backwards-compatible resource exports.`,
		Example: `  # Export all items as JSONL (streaming, recommended for large datasets)
  zotio export items --output data.jsonl

  # Export with limit
  zotio export items --limit 1000

  # Pipe to another tool
  zotio export items | jq '.key'`,
		Annotations: map[string]string{"mcp:writes-files": "true"},
		Args:        cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			validResources := map[string]bool{
				"collections": true,
				"items":       true,
				"searches":    true,
				"tags":        true,
			}
			validResourceList := []string{
				"collections",
				"items",
				"searches",
				"tags",
			}
			resource := args[0]
			if !validResources[resource] {
				return usageErr(fmt.Errorf("unknown resource %q; valid: %s", resource, strings.Join(validResourceList, ", ")))
			}
			if format != "jsonl" && format != "json" {
				return usageErr(fmt.Errorf("unknown export format %q: use jsonl or json", format))
			}
			if err := validateLimitFlag("--limit", limit); err != nil {
				return err
			}

			var err error

			// encode the optional resource id as one path segment.
			path := "/" + resource
			if len(args) > 1 {
				path += "/" + url.PathEscape(args[1])
			}

			var c *client.Client
			if flags.dataSource != "local" {
				c, err = flags.newClient()
				if err != nil {
					return err
				}
				if noCache {
					c.NoCache = true
				}
			}

			// Generation must not know whether it is writing to stdout or to a
			// file: only publication differs between them.
			runExport := func(writer *bufio.Writer) (int, error) {
				if flags.dataSource == "local" {
					params := map[string]string(nil)
					if len(args) == 1 && limit > 0 {
						params = map[string]string{"limit": strconv.Itoa(limit)}
					}
					data, _, getErr := resolveRead(cmd.Context(), nil, flags, resource, len(args) == 1, path, params, nil)
					if getErr != nil {
						return 0, classifyAPIError(getErr, flags)
					}
					return writeExport(writer, format, data, limit)
				}
				if len(args) > 1 {
					data, getErr := c.GetContext(cmd.Context(), path, nil)
					if getErr != nil {
						return 0, classifyAPIError(getErr, flags)
					}
					return writeExport(writer, format, data, limit)
				}
				items := make([]json.RawMessage, 0)
				emitPage := func(page []json.RawMessage) error {
					if format != "jsonl" {
						items = append(items, page...)
						return nil
					}
					for _, item := range page {
						if err := writeJSONLRecord(writer, item); err != nil {
							return err
						}
					}
					return nil
				}
				var fetched int
				var fetchErr error
				if isTagListing(path) && !isLocalZoteroAPI(c.Plane()) {
					// Web tag listings report Total-Results 0, so they end at a
					// confirmed empty page, not at the total (ADR 0010).
					fetched, fetchErr = exportWebTags(cmd.Context(), c, flags, path, limit, emitPage)
				} else {
					fetched, fetchErr = fetchExportPages(cmd.Context(), c, path, limit, emitPage)
				}
				if fetchErr != nil {
					return fetched, fetchErr
				}
				if format != "jsonl" {
					enc := json.NewEncoder(writer)
					enc.SetIndent("", "  ")
					return fetched, enc.Encode(items)
				}
				return fetched, nil
			}

			var count int
			var replaced bool
			if outputFile == "" {
				writer := bufio.NewWriter(cmd.OutOrStdout())
				count, err = runExport(writer)
				// Stdout keeps its historical behaviour: bytes generated before a
				// failure are still flushed, because a stream consumer has already
				// been handed everything up to that point.
				flushErr := writer.Flush()
				if err != nil {
					return err
				}
				if flushErr != nil {
					return fmt.Errorf("flushing export: %w", flushErr)
				}
				return nil
			}
			if flags.dryRun {
				// --dry-run still reads the source so the preview reports a real
				// record count, but it creates no file: no output, no temporary
				// and no <target>.lock sibling.
				if replaced, err = checkAtomicOutputTarget(outputFile); err != nil {
					return err
				}
				if count, err = runExport(bufio.NewWriter(io.Discard)); err != nil {
					return err
				}
			} else {
				lockPath, canonicalTarget, lockErr := outputWriterLockPath(outputFile)
				if lockErr != nil {
					return fmt.Errorf("resolving output path: %w", lockErr)
				}
				// The lock is taken before the first source read so a busy target
				// costs no API traffic, and it covers the atomic publication.
				if err := withPathWriterLock(cmd, lockPath, fmt.Sprintf("export to %q", canonicalTarget), func() error {
					// Re-running an export to the same path is a normal scripted
					// workflow, so an existing file is replaced, never refused; the
					// result says so instead of hiding it.
					if replaced, err = checkAtomicOutputTarget(outputFile); err != nil {
						return err
					}
					// A file is published atomically: a failure leaves whatever
					// artifact was already there instead of truncating it, and nothing
					// is flushed into a temporary file that is about to be discarded.
					return withAtomicOutputFile(outputFile, exportOutputFileMode, func(w io.Writer) error {
						writer := bufio.NewWriter(w)
						count, err = runExport(writer)
						if err != nil {
							return err
						}
						if flushErr := writer.Flush(); flushErr != nil {
							return fmt.Errorf("flushing export: %w", flushErr)
						}
						return nil
					})
				}); err != nil {
					return err
				}
			}
			result := exportFileResult{Output: outputFile, Format: format, Records: count, Replaced: replaced, DryRun: flags.dryRun}
			if flags.asJSON {
				return printRunReport(cmd.OutOrStdout(), result, commandJSONFlags(flags), !flags.dryRun)
			}
			if !flags.quiet {
				fmt.Fprintln(cmd.ErrOrStderr(), result.message())
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&format, "format", "jsonl", "Output format: jsonl or json")
	cmd.Flags().StringVarP(&outputFile, "output", "o", "", "Output file path (default: stdout)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum records to export (0 = no limit)")
	cmd.Flags().BoolVar(&noCache, "no-cache", false, "Bypass response cache for fresh data")
	// --no-cache belongs to the legacy resource-export form. Keep accepting
	// it for existing scripts, but do not advertise it on the parent
	// command: `export snapshot` always reads fresh data.
	_ = cmd.Flags().MarkHidden("no-cache")

	// paginated/resumable snapshot subcommand.
	cmd.AddCommand(newExportSnapshotCmd(flags))

	return cmd
}

func exportWebTags(ctx context.Context, c *client.Client, flags *rootFlags, path string, limit int, emit func([]json.RawMessage) error) (int, error) {
	data, err := walkLiveListPages(ctx, c, path, nil, 0, limit, nil)
	if err != nil {
		return 0, classifyAPIError(err, flags)
	}
	var tags []json.RawMessage
	if err := json.Unmarshal(data, &tags); err != nil {
		return 0, fmt.Errorf("decoding %s: %w", path, err)
	}
	return len(tags), emit(tags)
}
