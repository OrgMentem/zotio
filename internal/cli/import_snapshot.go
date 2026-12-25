// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

const snapshotImportOperation = "import.snapshot"

type snapshotCreateDescription struct {
	Resource string `json:"resource"`
	ItemType string `json:"item_type,omitempty"`
	Title    string `json:"title"`
}

type snapshotActionCounts struct {
	Create    int `json:"create"`
	Update    int `json:"update"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`
}

func (c snapshotActionCounts) add(action string, delta int) snapshotActionCounts {
	switch action {
	case "create":
		c.Create += delta
	case "update":
		c.Update += delta
	case "unchanged":
		c.Unchanged += delta
	case "skipped":
		c.Skipped += delta
	}
	return c
}

type snapshotImportSkip struct {
	Key            string   `json:"key"`
	Resource       string   `json:"resource"`
	Reason         string   `json:"reason"`
	ParentKey      string   `json:"parent_key,omitempty"`
	ParentStatus   string   `json:"parent_status,omitempty"`
	ParentResource string   `json:"parent_resource,omitempty"`
	SourceLinkMode string   `json:"source_link_mode,omitempty"`
	TargetLinkMode string   `json:"target_link_mode,omitempty"`
	Collections    []string `json:"collections,omitempty"`
}

type snapshotImportSummary struct {
	Source      string                          `json:"source"`
	Target      string                          `json:"target"`
	Mode        string                          `json:"mode"`
	Attachments string                          `json:"attachments"`
	Resources   map[string]snapshotActionCounts `json:"resources"`
	ItemTypes   map[string]snapshotActionCounts `json:"items_by_type"`
	Warnings    []string                        `json:"warnings"`
	Skips       []snapshotImportSkip            `json:"skips"`
}

func (s *snapshotImportSummary) count(resource, itemType, action string, delta int) {
	s.Resources[resource] = s.Resources[resource].add(action, delta)
	if itemType != "" {
		s.ItemTypes[itemType] = s.ItemTypes[itemType].add(action, delta)
	}
}

func (s *snapshotImportSummary) warn(format string, args ...any) {
	s.Warnings = append(s.Warnings, fmt.Sprintf(format, args...))
}

func newImportSnapshotCmd(flags *rootFlags) *cobra.Command {
	var attachments, source string
	cmd := &cobra.Command{
		Use:   "snapshot <file>",
		Short: "Restore or copy a JSONL snapshot by Zotero key",
		Long: `Read a JSONL file from export snapshot and its adjacent .manifest.json file.
Use the Web API to restore records to the source library or copy them to another
library. The preview names both libraries and lists the proposed writes.

The command keeps object keys. It leaves objects found only in the target
untouched. A snapshot contains no file bytes. The default --attachments metadata
keeps attachment records and annotations without copying files. Use
--attachments skip to omit those records. Group copies omit linked-file
attachments and their annotations.
A copy adjusts only related-item links (dc:relation) and keeps merge links intact.

The command previews by default. Use --yes to apply. For a large snapshot,
raise --max-changes to the number of creates and updates in the plan.
Updates to existing records require --allow-destructive.
In both modes, an approved update removes fields, tags, and memberships absent
from the archive record; the command never writes objects found only in the target.
Changing an item's trash state also hides or shows its children in the target.

After an interruption, run the command again to read the target's current state.
The command uses the same keys and checks versions before writes. It leaves
records that already match unchanged. Run zotio sync to refresh the local mirror.`,
		Example: `  zotio import snapshot library.jsonl --max-changes 6000
  zotio import snapshot library.jsonl --group 12345 --attachments skip --max-changes 6000 --yes`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if attachments != "metadata" && attachments != "skip" {
				return usageErr(fmt.Errorf("--attachments must be metadata or skip"))
			}
			if cmd.Flags().Changed("source-library") && source == "" {
				return usageErr(fmt.Errorf("--source-library must be users/<id> or groups/<id> with a real numeric ID"))
			}
			archive, err := readSnapshotArchive(args[0], source)
			if err != nil {
				return usageErr(err)
			}
			graph, err := buildSnapshotGraph(archive)
			if err != nil {
				return usageErr(err)
			}
			if flags.groupFanout || flags.group == groupFanoutAll {
				return usageErr(fmt.Errorf("import snapshot needs a single target; --group all is not supported"))
			}
			if err := demoLiveRefusal(cmd.CommandPath()); err != nil {
				return err
			}
			if flags.dataSource == "local" || flags.via == "connector" {
				return usageErr(fmt.Errorf("import snapshot uses the Web API; --data-source local and --via connector are not supported"))
			}
			if cmd.Flags().Changed("max-failures") || flags.maxFailures > 0 || cmd.Flags().Changed("continue-on-error") && !flags.continueOnError {
				return usageErr(fmt.Errorf("import snapshot writes in batches and continues after a rejected object; omit --max-failures and --continue-on-error=false"))
			}
			if flags.idempotent || flags.ignoreMissing {
				return usageErr(fmt.Errorf("import snapshot reconciles by key; --idempotent and --ignore-missing are not supported"))
			}
			return runImportSnapshot(cmd, flags, archive, graph, attachments)
		},
	}
	cmd.Flags().StringVar(&attachments, "attachments", "metadata", "Import attachment metadata without files, or skip attachments and their annotations (metadata or skip)")
	cmd.Flags().StringVar(&source, "source-library", "", "Source library as users/<id> or groups/<id> if the archive does not identify it")
	return cmd
}

func runImportSnapshot(cmd *cobra.Command, flags *rootFlags, archive snapshotArchive, graph snapshotGraph, attachments string) error {
	c, identity, err := snapshotWriteTarget(flags)
	if err != nil {
		return err
	}
	graph.excludeItems(archive, attachments, identity)
	target, err := readSnapshotTarget(c, flags, identity, archive, graph)
	if err != nil {
		return err
	}
	graph.excludeMismatchedAttachments(archive, target)
	if err := graph.orderTargetCollections(archive, target); err != nil {
		return usageErr(err)
	}
	summary := snapshotImportSummary{
		Source: archive.source, Target: identity, Mode: "restore", Attachments: attachments,
		Resources: make(map[string]snapshotActionCounts, len(snapshotImportResources)),
		ItemTypes: make(map[string]snapshotActionCounts), Warnings: []string{}, Skips: []snapshotImportSkip{},
	}
	if archive.source != identity {
		summary.Mode = "copy"
	}
	for _, resource := range snapshotImportResources {
		summary.Resources[resource] = snapshotActionCounts{}
	}
	groups, states, err := planSnapshotWrites(archive, target, graph, &summary)
	if err != nil {
		return usageErr(err)
	}
	apply := snapshotApply{c, archive, target, graph, states, &summary, liveSecrets(flags)}
	ops, batches := apply.operations(groups)
	var env mutation.Envelope
	var runErr error
	run := func() error {
		var err error
		env, err = runMutationWithWriteThrough(cmd.Context(), flags, snapshotImportOperation, ops, false, func(o *mutation.Options) {
			o.ContinueOnError = true
		})
		return err
	}
	group, groupTarget := strings.CutPrefix(identity, "groups/")
	if groupTarget && activeGroupIDLocked() != group {
		// A base URL can name a group without --group. Attribute the journal
		// to that group even when the installation started in personal scope.
		runErr = withLibraryScope(flags, fanoutLibrary{Type: "group", ID: group}, run)
	} else {
		runErr = run()
	}
	if env.Result != nil && env.Result.Summary.Applied == 0 && env.Result.Summary.Conflicts == 0 && !isJournalBarrier(runErr) {
		for _, batch := range batches {
			if batch.err != nil {
				runErr = classifyAPIError(batch.err, flags)
				break
			}
		}
	}
	if env.Result != nil && (env.Result.Summary.Applied > 0 || resultHasCommittedWrite(env.Result)) {
		sync := "zotio sync"
		if groupTarget {
			sync += " --group " + group
		}
		summary.warn("The local mirror for %s can be stale. Run %s to refresh it.", identity, sync)
	}
	return renderImportSnapshot(cmd, flags, env, summary, runErr)
}

func renderImportSnapshot(cmd *cobra.Command, flags *rootFlags, env mutation.Envelope, summary snapshotImportSummary, runErr error) error {
	out := cmd.OutOrStdout()
	if flags.quiet {
		if runErr != nil {
			return markRendered(runErr)
		}
		return nil
	}
	if flags.asJSON || flags.selectFields != "" || flags.compact || !isTerminal(out) {
		for _, warnings := range [][]string{env.Warnings, summary.Warnings} {
			for _, warning := range warnings {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning:", SanitizeForTerminal(warning))
			}
		}
		output := struct {
			mutation.Envelope
			Snapshot snapshotImportSummary `json:"snapshot"`
		}{env, summary}
		if err := printChangeResult(out, output, flags); err != nil && runErr == nil {
			return err
		}
		if runErr != nil {
			return markRendered(runErr)
		}
		return nil
	}
	fmt.Fprintf(out, "Snapshot %s: %s → %s\n", summary.Mode, summary.Source, summary.Target)
	for _, resource := range snapshotImportResources {
		counts := summary.Resources[resource]
		fmt.Fprintf(out, "%s: %d create · %d update · %d unchanged · %d skipped\n", resource, counts.Create, counts.Update, counts.Unchanged, counts.Skipped)
	}
	for _, skip := range summary.Skips {
		fmt.Fprintf(out, "  skip %s %s: %s", skip.Resource, skip.Key, skip.Reason)
		if skip.ParentKey != "" {
			fmt.Fprintf(out, " (parent %s: %s)", skip.ParentKey, skip.ParentStatus)
		}
		if skip.Reason == "attachment_mode_mismatch" {
			fmt.Fprintf(out, " (source: %q, target: %q)", skip.SourceLinkMode, skip.TargetLinkMode)
		}
		fmt.Fprintln(out)
	}
	env.Warnings = append(env.Warnings, summary.Warnings...)
	return renderMutationResult(cmd, flags, env, runErr, nil)
}
