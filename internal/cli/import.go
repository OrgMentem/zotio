// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// importFailure attributes one failed record to its input line.
type importFailure struct {
	Record int    `json:"record,omitempty"`
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

func reasonString(r any) string {
	switch v := r.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}

// importRejection reads a Zotero write response and returns the refusal of
// a record listed under "failed" (HTTP 200 can still reject objects).
func importRejection(raw json.RawMessage) error {
	var resp struct {
		Failed map[string]struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"failed"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &resp) != nil || len(resp.Failed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(resp.Failed))
	for k := range resp.Failed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	f := resp.Failed[keys[0]]
	return batchRefusal(fmt.Sprintf("zotero rejected the record (code %d): %s", f.Code, f.Message), f.Code)
}

func newImportCmd(flags *rootFlags) *cobra.Command {
	var inputFile string

	cmd := &cobra.Command{
		Use:   "import <resource>",
		Short: "Import data from JSONL file via API create/upsert calls",
		Long: `Import data from a JSONL file, sending up to 50 records per POST request.
Each line must be a valid JSON object. Failed records are logged to stderr
but do not stop processing the import.
Supported resources: items, collections, and searches.

Records are sent parents first: a record whose parentItem (items) or
parentCollection (collections) names the key of another input record goes in
a later request than that record, wherever it appears in the file. A record
in a parent cycle, or below one, fails without being sent; so does the child
of a record Zotero rejected. A parent that is not in the input must already
exist in the target library.

An API object as export writes it ({key, version, ..., data}) is unwrapped to
its data, as in items create. A keyed record with no version or version 0 is
created with that key; a keyed record with a non-zero version updates the
object at that version (an upsert guarded by it). Records with and without
keys never share a request.

The import previews by default and writes only under --yes; --dry-run always
wins over --yes. Every record that would be sent counts against --max-changes.`,
		Example: `  # Preview an import without sending anything (the default)
  zotio import <resource> --input data.jsonl

  # Apply the import
  zotio import <resource> --input data.jsonl --yes

  # Import from stdin
  cat data.jsonl | zotio import <resource> --input - --yes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resource := args[0]
			switch resource {
			case "items", "collections", "searches":
			default:
				return usageErr(fmt.Errorf("unsupported import resource %q; valid resources: items, collections, searches", resource))
			}
			if flags.via == "connector" || strings.TrimSpace(flags.connectorTarget) != "" {
				return usageErr(fmt.Errorf("import %s writes through the Web API; --via connector and --connector-target are not supported: use --via web, or zotio import file for the desktop connector", resource))
			}
			path := "/" + resource

			var reader io.Reader
			if inputFile == "-" || inputFile == "" {
				// A stdio MCP server pipes the JSON-RPC transport over
				// os.Stdin; reading it directly here would corrupt that
				// session. cmd.InOrStdin() honors whatever the caller (a
				// real terminal, or a test/MCP-installed reader) actually set.
				reader = cmd.InOrStdin()
			} else {
				f, err := os.Open(inputFile)
				if err != nil {
					return usageErr(fmt.Errorf("opening input file: %w", err))
				}
				defer f.Close()
				reader = f
			}

			scanner := bufio.NewScanner(reader)
			scanner.Buffer(make([]byte, 64<<10), 64<<20) // a note can be long

			// The whole input is parsed up front, before any gate check or
			// network call, so every well-formed line becomes a mutation.Op.
			// Blank/comment lines are tallied as "skipped" and never become an
			// op; a line that fails to parse is tallied as "failed" here (there
			// is nothing to gate, apply, or journal for it) without aborting
			// the scan of the remaining lines.
			var recs []importRecord
			var parseFailures []importFailure
			invalid := map[int]string{}
			var skipped, lineNo int
			for scanner.Scan() {
				lineNo++
				line := scanner.Text()
				// The JSON decoder turns other bytes into replacement
				// characters without a word.
				if !utf8.ValidString(line) {
					return usageErr(fmt.Errorf("line %d of the input is not valid UTF-8; convert the file to UTF-8 and import it again", lineNo))
				}
				if lineNo == 1 {
					line = strings.TrimPrefix(line, "\ufeff")
				}
				line = strings.TrimSpace(line)
				if line == "" || line[0] == '#' {
					skipped++
					continue
				}

				// Numbers stay exact until the keyed-version check has run.
				var body map[string]any
				decoder := json.NewDecoder(strings.NewReader(line))
				decoder.UseNumber()
				err := decoder.Decode(&body)
				if err == nil && decoder.Decode(new(any)) != io.EOF {
					err = errors.New("unexpected data after the JSON object")
				}
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "line %d: skipping invalid JSON: %v\n", lineNo, err)
					parseFailures = append(parseFailures, importFailure{Line: lineNo, Reason: "invalid JSON: " + err.Error()})
					continue
				}
				// JSON null decodes into a nil map without an error, but it is
				// not a JSON object and must not become a create op.
				if body == nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "line %d: skipping invalid JSON: not a JSON object\n", lineNo)
					parseFailures = append(parseFailures, importFailure{Line: lineNo, Reason: "invalid JSON: not a JSON object"})
					continue
				}
				rec, err := prepareImportRecord(resource, body, lineNo)
				if err != nil {
					invalid[len(recs)] = err.Error()
				}
				recs = append(recs, rec)
			}
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("reading input: %w", err)
			}
			plan := planImportOrder(resource, recs, invalid)
			localFailures := make([]importFailure, 0, len(plan.local))
			for r, reason := range plan.local {
				localFailures = append(localFailures, importFailure{Record: r + 1, Line: recs[r].line, Reason: reason})
			}

			// The client is resolved only when the run will actually apply, so
			// a preview (the default) never loads config or touches the
			// hybrid local/web write-route resolver.
			batch := &importBatch{flags: flags, resource: resource, path: path, recs: recs, plan: plan}
			if resolveMutationMode(flags).Apply {
				c, err := flags.newClient()
				if err != nil {
					return err
				}
				batch.client = c
			}
			ops := batch.ops()

			// Every record in a request reaches Zotero together, so a rejected
			// record cannot un-send its request-mates (ADR 0008).
			// ContinueOnError keeps the mutation run going past a failed
			// record instead of stopping at the first one, mirroring the
			// tolerant per-line semantics the parser above already applies.
			env, runErr := runMutation(cmd.Context(), flags, "import", ops, func(o *mutation.Options) {
				o.ContinueOnError = true
			})
			if env.Error != nil {
				// A gate rejection (max-changes/destructive) never touched the
				// network and has no per-record result to fold into the
				// succeeded/failed/skipped envelope; surface it directly.
				return renderMutationResult(cmd, flags, env, runErr, nil)
			}

			failures := slices.Concat(parseFailures, localFailures)
			if env.Result == nil {
				// Preview: show the plan, never an "Import complete" line.
				sortImportFailures(failures)
				if len(failures) > 0 {
					env.OK = false
					env.Plan.Summary.Invalid += len(failures)
				}
				if err := renderImportPreview(cmd, flags, env, runErr, path, batch, failures); err != nil {
					return err
				}
				// Unparseable lines and unsendable records were already
				// attributed on stderr; the preview must not exit 0 for input
				// apply would reject.
				if len(parseFailures) > 0 {
					return fmt.Errorf("import preview: %d input line(s) are not valid JSON", len(parseFailures))
				}
				if len(localFailures) > 0 {
					return fmt.Errorf("import preview: %d record(s) cannot be imported", len(localFailures))
				}
				return nil
			}

			succeeded := env.Result.Summary.Applied
			recordOf := make(map[string]int, len(ops))
			for pos := range ops {
				recordOf[ops[pos].ID] = plan.order[pos]
			}
			for _, item := range env.Result.Items {
				if item.Status == "applied" || item.Status == "no_op" {
					continue
				}
				r, ok := recordOf[item.OpID]
				if !ok {
					continue
				}
				reason := reasonString(item.Reason)
				if reason == "" {
					reason = item.Status
				}
				failures = append(failures, importFailure{Record: r + 1, Line: recs[r].line, Reason: reason})
			}
			sortImportFailures(failures)
			// Failed/Conflicts/NotAttempted all mean the record did not
			// succeed; counting them keeps a canceled run from exiting 0.
			failed := len(failures)
			for _, f := range failures {
				if f.Record > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "record %d (line %d): %s\n", f.Record, f.Line, SanitizeForTerminal(f.Reason))
				}
			}

			if failed > 0 && runErr == nil {
				runErr = errors.New("import incomplete: one or more records failed")
			}
			if len(parseFailures) > 0 || len(localFailures) > 0 {
				env.OK = false
			}
			if flags.asJSON || !isTerminal(cmd.OutOrStdout()) {
				if failures == nil {
					failures = []importFailure{}
				}
				// Retain record counters as additive fields on the standard
				// mutation envelope, including its durable journal reference.
				output := struct {
					mutation.Envelope
					Succeeded int             `json:"succeeded"`
					Failed    int             `json:"failed"`
					Skipped   int             `json:"skipped"`
					Failures  []importFailure `json:"failures"`
				}{env, succeeded, failed, skipped, failures}
				if !flags.quiet {
					if err := printChangeResult(cmd.OutOrStdout(), output, flags); err != nil && runErr == nil {
						return err
					}
				}
				if runErr != nil {
					return markRendered(runErr)
				}
				return nil
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}

	cmd.Flags().StringVarP(&inputFile, "input", "i", "", "Input JSONL file path (use - for stdin)")
	_ = cmd.MarkFlagRequired("input")

	cmd.AddCommand(newImportDoiCmd(flags))
	cmd.AddCommand(newImportUrlCmd(flags))
	cmd.AddCommand(newImportFileCmd(flags))
	cmd.AddCommand(newImportSnapshotCmd(flags))
	cmd.AddCommand(newImportScanCmd(flags))
	cmd.AddCommand(newImportPmidCmd(flags))
	cmd.AddCommand(newImportArxivCmd(flags))
	cmd.AddCommand(newImportIsbnCmd(flags))
	// Reviewable-import pipeline.
	cmd.AddCommand(newImportResolveCmd(flags))
	cmd.AddCommand(newImportDiscoverCmd(flags))
	cmd.AddCommand(newImportMonitorCmd(flags))
	cmd.AddCommand(newImportApplyCmd(flags))
	cmd.AddCommand(newImportReconcileCmd(flags))
	// Connector-backed PDF recognition and diagnostics.
	cmd.AddCommand(newImportPDFCmd(flags))
	cmd.AddCommand(newImportTargetsCmd(flags))
	cmd.AddCommand(newImportTranslatorsCmd(flags))

	return cmd
}

// sortImportFailures orders failures by input line: records are sent parents
// first, not in input order.
func sortImportFailures(failures []importFailure) {
	sort.SliceStable(failures, func(a, b int) bool { return failures[a].Line < failures[b].Line })
}

// renderImportPreview prints the plan for `import <resource>` without --yes:
// the mutation envelope for JSON or piped output, otherwise one row per
// record in send order so the operator can review exactly what --yes would
// POST, and in which request.
func renderImportPreview(cmd *cobra.Command, flags *rootFlags, env mutation.Envelope, runErr error, path string, batch *importBatch, failures []importFailure) error {
	for _, f := range failures {
		if f.Record > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "record %d (line %d): %s\n", f.Record, f.Line, SanitizeForTerminal(f.Reason))
		}
	}
	if flags.asJSON || !isTerminal(cmd.OutOrStdout()) {
		return renderMutationResult(cmd, flags, env, runErr, nil)
	}
	if flags.quiet {
		return runErr
	}
	out := cmd.OutOrStdout()
	chunks := importChunks(batch.recs, batch.plan)
	fmt.Fprintf(out, "Plan: %d planned in %d request(s) · POST %s (preview; pass --yes to apply)\n", env.Plan.Summary.Planned, len(chunks), path)
	shown := 0
	for number, ch := range chunks {
		for pos := ch.start; pos < ch.end; pos++ {
			if shown == 50 {
				fmt.Fprintf(out, "… %d more\n", len(batch.plan.order)-50)
				return runErr
			}
			shown++
			r := batch.plan.order[pos]
			data, _ := json.Marshal(batch.recs[r].body)
			text, cut := truncateRunes(string(data), 100)
			if cut {
				text += "…"
			}
			fmt.Fprintln(out, SanitizeForTerminal(fmt.Sprintf("  [planned] request %d, %s: %s", number+1, batch.recs[r].label(r), text)))
		}
	}
	return runErr
}
