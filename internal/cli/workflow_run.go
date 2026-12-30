// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"zotio/internal/cliutil"
	"zotio/internal/mutation"

	"github.com/spf13/cobra"
)

const (
	workflowRunOutputLimit             = 64 * 1024
	workflowRunModePreview             = "preview"
	workflowRunModeApply               = "apply"
	workflowRunCheckpointSchemaVersion = 7
	// Version 6 checkpoints do not say that the base URL alone named the group:
	// their steps with a --config of their own did not inherit it. An older
	// zotio refuses version 7, because it would send those steps to the group.
	// Version 5 checkpoints do not record the inherited --config: their steps
	// used the default configuration.
	// Version 4 checkpoints record the approved group but not the library;
	// they are still resumed for the personal library.
	workflowRunGroupCheckpointVersion = 4
	// workflowRunScopeCheckpointVersion is the first that always records the
	// group of a group run, also of one that only the base URL named.
	workflowRunScopeCheckpointVersion = 7
	// Older incomplete checkpoints lack an approved group and trigger owner.
	// Still read their completion records so tail and watch can acknowledge them.
	workflowRunOldestCompletionVersion = 2
	// workflowRunTriggerMaxEvents bounds the change batch a triggered run can
	// read. A larger batch is not cut down to a partial key list: the caller
	// skips the run (see tailWorkflowTrigger).
	workflowRunTriggerMaxEvents = 500
	// workflowRunSelectorMaxLength and workflowRunSelectorMaxSteps bound a
	// JSON selector (see parseWorkflowRunSelector).
	workflowRunSelectorMaxLength = 256
	workflowRunSelectorMaxSteps  = 32
)

// InstallRuntimeHooks installs the mutation hooks used by production entry
// points. Reinstalling the same hooks is safe for MCP startup and CLI calls.
func InstallRuntimeHooks() {
	mutationJournalRecorder = recordMutationJournal
	mutationOutcomeRecorder = recordMutationOutcome
	mirrorWriteThrough = applyMirrorWriteThrough
	mirrorPermanentDelete = reapPermanentDeleteNow
}

var activeWorkflowRunID string

type workflowRunSpec struct {
	Steps           []workflowRunStepSpec `json:"steps"`
	Vars            map[string]string     `json:"vars,omitempty"`
	ContinueOnError bool                  `json:"continue_on_error"`
}

type workflowRunStepSpec struct {
	Name      string   `json:"name,omitempty"`
	Args      []string `json:"args"`
	StdinFrom string   `json:"stdin_from,omitempty"`
	// StdinSelect pipes JSON-selected values from the stdin_from step's
	// output, one per line, instead of the raw output.
	StdinSelect string `json:"stdin_select,omitempty"`
	// StdinTrigger pipes JSON-selected values from the trigger batch, one per
	// line. It excludes stdin_from.
	StdinTrigger string               `json:"stdin_trigger,omitempty"`
	When         *workflowRunStepWhen `json:"when,omitempty"`
}

type workflowRunStepWhen struct {
	Step string `json:"step"`
	Is   string `json:"is"`
}

// The outcome renders before the steps: MCP cuts a large result to its start.
type workflowRunReport struct {
	OK               bool     `json:"ok"`
	Mode             string   `json:"mode"`
	RunID            string   `json:"run_id,omitempty"`
	DestructiveSteps []string `json:"destructive_steps,omitempty"`
	// Warnings name checkpoint libraries the run could not confirm and so
	// used as recorded, and spec keys a resumed run ignores.
	Warnings []string                `json:"warnings,omitempty"`
	Steps    []workflowRunStepReport `json:"steps"`
}

// workflowRunWarnings drops empty warnings; nil when none remain.
func workflowRunWarnings(warnings []string) []string {
	var out []string
	for _, warning := range warnings {
		if warning != "" {
			out = append(out, warning)
		}
	}
	return out
}

// workflowRunInvocation carries the caller-owned approval and resume knobs.
type workflowRunInvocation struct {
	Yes              bool
	DryRun           bool
	Resume           bool
	AllowDestructive bool
	Agent            bool
	NoInput          bool
	Group            string
	// GroupFromBase says that no selector chose Group: the base URL of Config
	// names it. A step with its own --config then does not inherit it.
	GroupFromBase bool
	Config        string // --config path the steps inherit
	// MaxChanges caps every mutation of the run; nil leaves each step to its
	// own --max-changes and the default cap.
	MaxChanges   *int
	VarOverrides []string // NAME=value, same syntax as --var
	// Trigger is the change batch that started this run. It is read-only
	// data for the steps and never approves a write: only Yes applies.
	Trigger *workflowRunTrigger
	// Tail and watch record a run ID before dispatch and acknowledge the
	// run only after its completion record exists. The checkpoint keeps the
	// owner kind with the run ID so standalone --resume can publish that record.
	OwnerKind string
	RunID     string
}

type workflowRunStepReport struct {
	Index       int           `json:"index"`
	Name        string        `json:"name,omitempty"`
	Args        []string      `json:"args"`
	OK          bool          `json:"ok"`
	Status      string        `json:"status"`
	Reason      string        `json:"reason,omitempty"`
	Error       string        `json:"error,omitempty"`
	Output      string        `json:"output"`
	Destructive bool          `json:"destructive,omitempty"`
	Plan        []mutation.Op `json:"plan,omitempty"`
	ops         []mutation.Op // the planned operations that change something, for the preview line of watch and tail
}

func newWorkflowRunCmd(flags *rootFlags) *cobra.Command {
	var resume bool
	var allowDestructive bool
	var varOverrides []string

	cmd := &cobra.Command{
		Use:   "run <file.json>",
		Short: "Preview or apply a declarative multi-step workflow",
		Long: `Runs a declarative workflow spec in process. By default, every step that
changes anything is previewed with --dry-run: library writes, local state
writes, and steps that write a local file (an export, a report, a baseline).
Steps that change nothing run normally. A preview does not deliver a step's
--deliver file or webhook output; the step report says so.

Specs may declare top-level "vars" and use ${vars.NAME} in step arguments.
Override declared values with repeatable --var NAME=value. Arguments may also
use ${steps.NAME.output}, the trimmed output of an earlier named step, or
${steps.NAME.json:PATH}, one string, number, or boolean selected from that
step's JSON output. A step can pipe an earlier step's raw output with
"stdin_from"; add "stdin_select": "PATH" to pipe the selected JSON values
instead, one per line. A missing, malformed, or incompatible selection fails
the step, and a selection with no values skips it. "when" can run a step only
when an earlier step is ok, failed, or skipped. In preview mode, substituted
step outputs are preview outputs.

A run started by tail --workflow can read its change batch: the selector
${trigger.json:PATH} and "stdin_trigger": "PATH" select from
{"source", "resource", "events": [{"event", "resource", "key"}],
"upsert_keys", "trash_keys", "delete_keys"}. "stdin_trigger": "upsert_keys"
feeds --keys-from -. The batch is data; it never approves a write.

Pass --yes once to apply the whole workflow. A step may declare
--allow-destructive, but apply also requires --allow-destructive on workflow run.
The preview marks destructive steps and shows their plans.
Steps inherit --group and --config unless they set their own; a group stored in
a step's --profile counts as its own. --max-changes caps
each mutation of every step; a step can only lower it. Resume requires the same
outer group and config as the original run.
Steps do not inherit --data-source, --via, --connector-target, --timeout,
--rate-limit, --no-cache, --continue-on-error, --max-failures, --ignore-missing,
or --allow-zotero-cloud. workflow run refuses them; put them in the args of each
step that needs them.
Each mutation gets its own journal run_id. All mutations share a workflow_run_id
(zotio journal list --workflow <workflow-run-id>); undo each entry by its run_id.
Steps apply in order. There is no rollback: if a step fails, earlier writes stay
applied. The run stops at the first failed step unless the spec sets
"continue_on_error". A failed or interrupted applied run keeps its checkpoint
sidecar; continue it with --yes --resume, which skips the completed steps.

A key the runner does not know is refused with exit 2 before any step runs.
"description", "$comment", and "$schema" are accepted anywhere and ignored.`,
		Example: `  zotio workflow run workflow.json
  zotio workflow run workflow.json --var PROJECT=demo
  zotio workflow run workflow.json --yes
  zotio workflow run workflow.json --yes --resume
  {"steps":[{"name":"diagnose","args":["library","health","--for","all","--json"]},{"name":"fix","args":["items","enrich","--missing-doi","--keys-from","-"],"stdin_from":"diagnose","stdin_select":"findings[kind=missing_doi].item_key"}]}`,
		Args: cobra.ExactArgs(1),
		// Workflow specs can execute arbitrary CLI argument vectors. Keep this
		// local-file runner off the MCP command surface rather than bypassing its
		// per-command flag allowlist.
		Annotations: map[string]string{
			"mcp:hidden":    "true",
			"mcp:read-only": "false",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := runWorkflowRunFile(cmd.Context(), args[0], workflowRunInvocation{
				Yes:              flags.yes,
				DryRun:           flags.dryRun,
				Resume:           resume,
				AllowDestructive: allowDestructive,
				Agent:            flags.agent,
				NoInput:          flags.noInput,
				Group:            flags.group,
				GroupFromBase:    flags.groupFromBase,
				Config:           flags.configPath,
				MaxChanges:       workflowRunMaxChanges(flags),
				VarOverrides:     varOverrides,
			})
			err = withCancelCause(cmd.Context(), err)
			if len(report.Steps) > 0 {
				if renderErr := renderWorkflowRunReport(cmd, flags, report); renderErr != nil && err == nil {
					return renderErr
				}
			} else {
				printWorkflowRunWarnings(cmd, report)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&resume, "resume", false, "Resume an interrupted applied workflow from its checkpoint sidecar")
	cmd.Flags().BoolVar(&allowDestructive, "allow-destructive", false, "Allow destructive workflow steps (also required when a step declares --allow-destructive)")
	cmd.Flags().StringArrayVar(&varOverrides, "var", nil, "Override a declared workflow variable (NAME=value)")
	return cmd
}

// runWorkflowRunFile executes the full workflow lifecycle without rendering.
func runWorkflowRunFile(ctx context.Context, specPath string, inv workflowRunInvocation) (workflowRunReport, error) {
	// Checkpoints are keyed by the canonical group; a selector without one
	// (0, or digits beyond any group ID) would key the personal library's.
	if inv.Group != "" && canonicalGroupID(inv.Group) == "" {
		return workflowRunReport{}, usageErr(fmt.Errorf("invalid --group value %q: a Zotero group ID is a positive number", inv.Group))
	}
	// Absolute, so the path the checkpoint records names the same file from
	// any working directory.
	configPath := strings.TrimSpace(inv.Config)
	if configPath != "" {
		absolute, err := filepath.Abs(configPath)
		if err != nil {
			return workflowRunReport{}, configErr(fmt.Errorf("resolving --config %q: %w", configPath, err))
		}
		configPath = absolute
	}
	spec, rawSpec, keyWarning, err := loadWorkflowRunSpecFile(specPath, inv.Resume)
	if err != nil {
		return workflowRunReport{}, err
	}
	resolvedVars, err := resolveWorkflowRunVars(spec.Vars, inv.VarOverrides)
	if err != nil {
		return workflowRunReport{}, usageErr(err)
	}
	if inv.Resume && (!inv.Yes || inv.DryRun) {
		return workflowRunReport{}, usageErr(fmt.Errorf("--resume requires --yes without --dry-run; resume continues an already-approved run"))
	}
	// Only a spec that reads trigger values receives the batch, so a spec
	// that reads none runs and checkpoints exactly like an untriggered run.
	readsTrigger := workflowRunSpecReadsTrigger(spec)
	var trigger *workflowRunTrigger
	if readsTrigger {
		trigger = inv.Trigger
		if trigger == nil && !inv.Resume {
			return workflowRunReport{}, preconditionErr(fmt.Errorf("workflow spec %q reads trigger values (${trigger.json:...} or stdin_trigger), but this run has no trigger batch; start it with tail --workflow, or continue an interrupted triggered run with --yes --resume", specPath))
		}
	}

	// libraryWarnings name checkpoint libraries this run could not confirm,
	// after any unknown spec keys that a resume tolerates.
	libraryWarnings := []string{keyWarning}
	execution := workflowRunExecution{
		Mode:             workflowRunModePreview,
		Vars:             resolvedVars,
		Trigger:          trigger,
		Group:            inv.Group,
		GroupFromBase:    inv.GroupFromBase,
		Config:           configPath,
		MaxChanges:       inv.MaxChanges,
		AllowDestructive: inv.AllowDestructive,
	}
	if inv.Yes && !inv.DryRun {
		if err := workflowRunDestructiveConsent(spec, inv.AllowDestructive); err != nil {
			return workflowRunReport{}, err
		}
		// The checkpoint belongs to one library. Groups keep their own file,
		// so another library's run of the spec neither blocks nor resumes nor
		// clears it. Steps inherit --config, so the library comes from the
		// same configuration. Only an explicit selector (--group, or the base URL's
		// library) is recorded: the API key's owner names the Web write
		// account, not the desktop library a run reads.
		library, err := explicitLibraryIdentityFor(configPath, inv.Group)
		if err != nil {
			return workflowRunReport{}, err
		}
		// The canonical group keys the file and every comparison; the run and
		// its steps keep the selector as typed, which names their mirror.
		group := canonicalGroupID(inv.Group)
		migrated, err := migrateLegacyGroupWorkflowRunCheckpoint(specPath, group)
		if err != nil {
			return workflowRunReport{}, err
		}
		libraryWarnings = append(libraryWarnings, migrated)
		checkpointPath := workflowRunScopedCheckpointPath(specPath, group)
		specSHA256 := workflowRunSpecSHA256(rawSpec)
		checkpoint := workflowRunCheckpoint{
			SchemaVersion: workflowRunCheckpointSchemaVersion,
			SpecSHA256:    specSHA256,
			Vars:          cloneWorkflowRunVars(resolvedVars),
			Trigger:       trigger,
			Group:         inv.Group,
			GroupFromBase: inv.GroupFromBase,
			Config:        configPath,
			Library:       library,
			OwnerKind:     inv.OwnerKind,
		}

		if inv.Resume {
			checkpoint, err = readWorkflowRunCheckpoint(checkpointPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return workflowRunReport{}, fmt.Errorf("--resume requires an existing checkpoint at %q for %s", checkpointPath, describeWorkflowRunScope(inv.Group))
				}
				return workflowRunReport{}, unreadableWorkflowRunCheckpointErr(checkpointPath, err)
			}
			// Checked before a completed run is cleared and reported.
			warning, err := requireWorkflowRunCheckpointLibrary(checkpointPath, checkpoint, group, library)
			if err != nil {
				return workflowRunReport{}, err
			}
			libraryWarnings = append(libraryWarnings, warning)
			if checkpoint.Config != configPath {
				return workflowRunReport{}, preconditionErr(fmt.Errorf("workflow checkpoint %q was approved with --config=%q; pass the same --config to resume", checkpointPath, checkpoint.Config))
			}
			if checkpoint.Done {
				report, err := clearCompletedWorkflowRunCheckpoint(checkpointPath, checkpoint)
				report.Warnings = workflowRunWarnings(libraryWarnings)
				return report, err
			}
			completed, err := validateWorkflowRunCheckpoint(checkpoint, specSHA256, checkpointPath, len(spec.Steps), resolvedVars)
			if err != nil {
				return workflowRunReport{}, err
			}
			if canonicalGroupID(checkpoint.Group) != canonicalGroupID(inv.Group) {
				return workflowRunReport{}, preconditionErr(fmt.Errorf("workflow checkpoint %q was approved with --group=%q; pass the same --group to resume", checkpointPath, checkpoint.Group))
			}
			// A step can name its own --group or --config; its account can
			// have changed since it ran, and its output is reused as is.
			stepWarnings, err := requireWorkflowRunStepTargets(checkpointPath, completed, spec.Steps, workflowRunExecution{Group: checkpoint.Group, GroupFromBase: checkpoint.GroupFromBase})
			if err != nil {
				return workflowRunReport{}, err
			}
			libraryWarnings = append(libraryWarnings, stepWarnings...)
			// Resume replays the batch the run was approved with, never a
			// newer one.
			if readsTrigger {
				if checkpoint.Trigger == nil {
					return workflowRunReport{}, fmt.Errorf("workflow checkpoint %q has no trigger batch, but the spec reads trigger values; delete %q to start over", checkpointPath, checkpointPath)
				}
				trigger = checkpoint.Trigger
			}
			execution.Completed = completed
		} else {
			exists, err := workflowRunCheckpointExists(checkpointPath)
			if err != nil {
				return workflowRunReport{}, err
			}
			if exists {
				// A completed checkpoint is not an interrupted run: every step
				// already ran and only its removal was cut short.
				prior, readErr := readWorkflowRunCheckpoint(checkpointPath)
				if readErr != nil {
					return workflowRunReport{}, unreadableWorkflowRunCheckpointErr(checkpointPath, readErr)
				}
				warning, err := requireWorkflowRunCheckpointLibrary(checkpointPath, prior, group, library)
				if err != nil {
					return workflowRunReport{}, err
				}
				libraryWarnings = append(libraryWarnings, warning)
				if prior.Done {
					// Only an invocation without a caller leaves a completed
					// checkpoint. A caller-owned run never touches it: that
					// record is the standalone retry's only guard.
					if inv.OwnerKind != "" {
						return workflowRunReport{}, preconditionErr(fmt.Errorf("a completed workflow run %s awaits acknowledgement at %q; run `workflow run` on this spec once to clear it", prior.RunID, checkpointPath))
					}
					// Older checkpoints do not record the group.
					if prior.SpecSHA256 == specSHA256 &&
						workflowRunVarsEqual(prior.Vars, resolvedVars) &&
						prior.Config == configPath &&
						(prior.SchemaVersion < workflowRunGroupCheckpointVersion || canonicalGroupID(prior.Group) == group) &&
						workflowRunTriggersEqual(prior.Trigger, trigger) {
						// The operator is retrying a run that already
						// finished: report it, do not repeat it.
						report, err := clearCompletedWorkflowRunCheckpoint(checkpointPath, prior)
						report.Warnings = workflowRunWarnings(libraryWarnings)
						return report, err
					}
					// Different inputs are a genuinely new run.
					if err := os.Remove(checkpointPath); err != nil && !os.IsNotExist(err) {
						return workflowRunReport{}, fmt.Errorf("remove completed workflow checkpoint %q: %w", checkpointPath, err)
					}
					exists = false
				}
			}
			if exists {
				return workflowRunReport{}, fmt.Errorf("an interrupted workflow run exists at %q; pass --resume to continue or reconcile completed writes before deleting the checkpoint to start over", checkpointPath)
			}
			checkpoint.RunID = inv.RunID
			if checkpoint.RunID == "" {
				checkpoint.RunID = mutation.NewRunID(time.Now())
			}
			if err := writeWorkflowRunCheckpoint(checkpointPath, checkpoint); err != nil {
				return workflowRunReport{}, err
			}
		}

		execution = workflowRunExecution{
			Mode:             workflowRunModeApply,
			RunID:            checkpoint.RunID,
			Vars:             resolvedVars,
			Agent:            inv.Agent,
			NoInput:          inv.NoInput,
			AllowDestructive: inv.AllowDestructive,
			Completed:        execution.Completed,
			Checkpoint:       &checkpoint,
			CheckpointPath:   checkpointPath,
			Trigger:          trigger,
			Group:            checkpoint.Group,
			GroupFromBase:    checkpoint.GroupFromBase,
			Config:           configPath,
			MaxChanges:       inv.MaxChanges,
		}
	}

	var report workflowRunReport
	var executionErr error
	if execution.Mode == workflowRunModeApply {
		report, executionErr = executeWorkflowRunSpecWithRunID(ctx, spec, execution)
	} else {
		execution.Agent = inv.Agent
		execution.NoInput = inv.NoInput
		report, executionErr = executeWorkflowRunSpecWithOptions(ctx, spec, execution)
	}
	report.Warnings = workflowRunWarnings(libraryWarnings)
	if executionErr == nil && execution.Mode == workflowRunModeApply && report.OK {
		// Deleting the checkpoint is what lets the next invocation start over,
		// so completion is recorded durably first.
		if execution.Checkpoint.OwnerKind != "" {
			// A caller owns this run's acknowledgement. Its completion record
			// is a file of its own, keyed by run ID, so no other invocation
			// of the spec can remove it; only the caller releases it.
			done := *execution.Checkpoint
			done.Done = true
			completionPath := workflowRunCompletionPath(specPath, done.RunID)
			if err := writeWorkflowRunCheckpoint(completionPath, done); err != nil {
				executionErr = fmt.Errorf("record workflow completion in %q: %w", completionPath, err)
			} else if err := os.Remove(execution.CheckpointPath); err != nil && !os.IsNotExist(err) {
				executionErr = fmt.Errorf("remove workflow checkpoint %q: %w", execution.CheckpointPath, err)
			}
		} else {
			// A kill between the write and the delete leaves a completed
			// checkpoint the next invocation recognizes instead of repeating
			// every step.
			execution.Checkpoint.Done = true
			if err := writeWorkflowRunCheckpoint(execution.CheckpointPath, *execution.Checkpoint); err != nil {
				executionErr = fmt.Errorf("record workflow completion in checkpoint %q: %w", execution.CheckpointPath, err)
			} else if err := os.Remove(execution.CheckpointPath); err != nil && !os.IsNotExist(err) {
				executionErr = fmt.Errorf("remove workflow checkpoint %q: %w", execution.CheckpointPath, err)
			}
		}
	}
	if executionErr != nil {
		return report, executionErr
	}
	if !report.OK {
		return report, fmt.Errorf("workflow failed: %d step(s) failed", workflowRunFailureCount(report))
	}
	return report, nil
}

func readWorkflowRunSpec(path string) (workflowRunSpec, error) {
	spec, _, err := readWorkflowRunSpecFile(path)
	return spec, err
}

func readWorkflowRunSpecFile(path string) (workflowRunSpec, []byte, error) {
	spec, data, _, err := loadWorkflowRunSpecFile(path, false)
	return spec, data, err
}

// loadWorkflowRunSpecFile refuses a key the runner does not know: dropping a
// misspelled "when" would apply its step unconditionally. A resume returns a
// warning instead. Its checkpoint is bound to the file's exact bytes, so a run
// approved by a version that ignored the key could otherwise never finish.
func loadWorkflowRunSpecFile(path string, resume bool) (workflowRunSpec, []byte, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return workflowRunSpec{}, nil, "", usageErr(fmt.Errorf("workflow spec file %q does not exist", path))
		}
		return workflowRunSpec{}, nil, "", fmt.Errorf("read workflow spec %q: %w", path, err)
	}

	var spec workflowRunSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return workflowRunSpec{}, nil, "", fmt.Errorf("parse workflow spec %q: %w", path, err)
	}
	unknown, err := workflowRunUnknownKeys(data)
	if err != nil {
		return workflowRunSpec{}, nil, "", fmt.Errorf("parse workflow spec %q: %w", path, err)
	}
	var warning string
	if unknown != "" {
		if !resume {
			return workflowRunSpec{}, nil, "", usageErr(fmt.Errorf("workflow spec %q: %s", path, unknown))
		}
		warning = fmt.Sprintf("workflow spec %q: %s; ignored to finish the approved run, but a new run refuses it", path, unknown)
	}
	if len(spec.Steps) == 0 {
		return workflowRunSpec{}, nil, "", fmt.Errorf("workflow spec %q must contain at least one step", path)
	}
	if err := validateWorkflowRunSpec(spec); err != nil {
		return workflowRunSpec{}, nil, "", err
	}
	return spec, data, warning, nil
}

var workflowRunVariableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func validateWorkflowRunSpec(spec workflowRunSpec) error {
	for name := range spec.Vars {
		if !workflowRunVariableName.MatchString(name) {
			return fmt.Errorf("workflow variable %q has an invalid name", name)
		}
	}

	earlierStepNames := make(map[string]struct{}, len(spec.Steps))
	for i, step := range spec.Steps {
		stepIndex := i + 1
		if step.Name != "" {
			if _, exists := earlierStepNames[step.Name]; exists {
				return fmt.Errorf("workflow step %d has duplicate name %q", stepIndex, step.Name)
			}
		}
		if workflowRunStepInvokesWorkflow(step.Args) {
			return fmt.Errorf("workflow step %d invokes %q; workflow run cannot invoke workflow commands", stepIndex, "workflow")
		}
		for _, arg := range step.Args {
			if workflowRunStepOwnsFlag(arg) {
				return fmt.Errorf("workflow step %d includes %q; the workflow owns approval: pass --yes to zotio workflow run itself", stepIndex, arg)
			}
		}
		if step.StdinFrom != "" {
			if _, exists := earlierStepNames[step.StdinFrom]; !exists {
				return fmt.Errorf("workflow step %d stdin_from %q must name an earlier step", stepIndex, step.StdinFrom)
			}
		}
		if step.StdinSelect != "" {
			if step.StdinFrom == "" {
				return fmt.Errorf("workflow step %d stdin_select needs stdin_from to name the step whose JSON output it selects from", stepIndex)
			}
			if _, err := parseWorkflowRunSelector(step.StdinSelect); err != nil {
				return fmt.Errorf("workflow step %d stdin_select: %w", stepIndex, err)
			}
		}
		if step.StdinTrigger != "" {
			if step.StdinFrom != "" {
				return fmt.Errorf("workflow step %d sets both stdin_from and stdin_trigger; a step reads stdin from one source", stepIndex)
			}
			if _, err := parseWorkflowRunSelector(step.StdinTrigger); err != nil {
				return fmt.Errorf("workflow step %d stdin_trigger: %w", stepIndex, err)
			}
		}
		if step.When != nil {
			if _, exists := earlierStepNames[step.When.Step]; !exists {
				return fmt.Errorf("workflow step %d when.step %q must name an earlier step", stepIndex, step.When.Step)
			}
			if step.When.Is != "ok" && step.When.Is != "failed" && step.When.Is != "skipped" {
				return fmt.Errorf("workflow step %d when.is %q must be one of ok, failed, skipped", stepIndex, step.When.Is)
			}
		}
		for _, arg := range step.Args {
			if err := validateWorkflowRunStepArgPlaceholders(arg, stepIndex, spec.Vars, earlierStepNames); err != nil {
				return err
			}
		}
		if step.Name != "" {
			earlierStepNames[step.Name] = struct{}{}
		}
	}
	return nil
}

func validateWorkflowRunStepArgPlaceholders(arg string, stepIndex int, vars map[string]string, earlierStepNames map[string]struct{}) error {
	for offset := 0; offset < len(arg); {
		start := strings.Index(arg[offset:], "${")
		if start == -1 {
			return nil
		}
		start += offset
		end := strings.IndexByte(arg[start+2:], '}')
		if end == -1 {
			return workflowRunInvalidPlaceholderError(stepIndex, arg[start:])
		}
		end += start + 2
		text := arg[start : end+1]
		placeholder, ok := workflowRunParsePlaceholder(text)
		if !ok {
			return workflowRunInvalidPlaceholderError(stepIndex, text)
		}
		switch placeholder.kind {
		case "vars":
			if _, exists := vars[placeholder.name]; !exists {
				return workflowRunInvalidPlaceholderError(stepIndex, text)
			}
		case "steps":
			if _, exists := earlierStepNames[placeholder.name]; !exists {
				return workflowRunInvalidPlaceholderError(stepIndex, text)
			}
		}
		if placeholder.selector != "" {
			if _, err := parseWorkflowRunArgumentSelector(placeholder.selector); err != nil {
				return fmt.Errorf("workflow step %d placeholder %q: %w", stepIndex, text, err)
			}
		}
		offset = end + 1
	}
	return nil
}

func workflowRunInvalidPlaceholderError(stepIndex int, placeholder string) error {
	return fmt.Errorf("workflow step %d has invalid placeholder %q", stepIndex, placeholder)
}

// workflowRunPlaceholder is one parsed ${...} reference in a step argument.
type workflowRunPlaceholder struct {
	kind     string // "vars", "steps", or "trigger"
	name     string // variable or step name; empty for trigger
	selector string // JSON selector; empty for vars and raw step output
}

func workflowRunParsePlaceholder(text string) (workflowRunPlaceholder, bool) {
	if !strings.HasPrefix(text, "${") || !strings.HasSuffix(text, "}") {
		return workflowRunPlaceholder{}, false
	}
	value := text[2 : len(text)-1]
	if strings.HasPrefix(value, "vars.") {
		name := strings.TrimPrefix(value, "vars.")
		return workflowRunPlaceholder{kind: "vars", name: name}, name != ""
	}
	if selector, ok := strings.CutPrefix(value, "trigger.json:"); ok {
		return workflowRunPlaceholder{kind: "trigger", selector: selector}, selector != ""
	}
	if rest, ok := strings.CutPrefix(value, "steps."); ok {
		if name, selector, ok := strings.Cut(rest, ".json:"); ok {
			return workflowRunPlaceholder{kind: "steps", name: name, selector: selector}, name != "" && selector != ""
		}
	}
	if strings.HasPrefix(value, "steps.") && strings.HasSuffix(value, ".output") {
		name := strings.TrimSuffix(strings.TrimPrefix(value, "steps."), ".output")
		return workflowRunPlaceholder{kind: "steps", name: name}, name != ""
	}
	return workflowRunPlaceholder{}, false
}

// workflowRunSpecReadsTrigger reports whether any step reads the trigger
// batch. A validated spec has only well-formed placeholders, so a
// "${trigger." prefix is always a trigger selector.
func workflowRunSpecReadsTrigger(spec workflowRunSpec) bool {
	for _, step := range spec.Steps {
		if step.StdinTrigger != "" {
			return true
		}
		for _, arg := range step.Args {
			if strings.Contains(arg, "${trigger.") {
				return true
			}
		}
	}
	return false
}

func resolveWorkflowRunVars(specVars map[string]string, overrides []string) (map[string]string, error) {
	resolved := cloneWorkflowRunVars(specVars)
	for _, override := range overrides {
		name, value, ok := strings.Cut(override, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("--var %q must be NAME=value", override)
		}
		if _, declared := specVars[name]; !declared {
			return nil, fmt.Errorf("--var %q names a variable not declared in the workflow spec", name)
		}
		if resolved == nil {
			resolved = make(map[string]string, len(specVars))
		}
		resolved[name] = value
	}
	return resolved, nil
}

func cloneWorkflowRunVars(vars map[string]string) map[string]string {
	if len(vars) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(vars))
	for name, value := range vars {
		cloned[name] = value
	}
	return cloned
}

func workflowRunStepOwnsFlag(arg string) bool {
	for _, flag := range []string{"--yes", "--dry-run", "--resume"} {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

// A declaration with a dynamic value also requires caller consent. This check
// runs before any step, so earlier writes cannot precede the refusal.
func workflowRunStepDeclaresDestructive(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--allow-destructive" {
			return true
		}
		if value, ok := strings.CutPrefix(arg, "--allow-destructive="); ok {
			enabled, err := strconv.ParseBool(value)
			if err != nil || enabled {
				return true
			}
		}
	}
	return false
}

func workflowRunDestructiveConsent(spec workflowRunSpec, allowed bool) error {
	if allowed {
		return nil
	}
	var steps []string
	for i, step := range spec.Steps {
		if workflowRunStepDeclaresDestructive(step.Args) {
			steps = append(steps, fmt.Sprintf("%d (%s)", i+1, step.Name))
		}
	}
	if len(steps) != 0 {
		return preconditionErr(fmt.Errorf("destructive workflow steps %s require --allow-destructive on workflow run itself", strings.Join(steps, ", ")))
	}
	return nil
}

func workflowRunStepInvokesWorkflow(args []string) bool {
	positionals := workflowRunStepPositionals(args)
	return len(positionals) > 0 && positionals[0] == "workflow"
}

func workflowRunStepPositionals(args []string) []string {
	return workflowRunStepPositionalsWithRoot(RootCmd(), args)
}

// workflowRunStepPositionalsWithRoot retains command-selecting arguments while
// discarding flags and their values. The current command's FlagSet is consulted
// before consuming a following token, so a value such as `5` in
// `items list --limit 5` cannot be mistaken for a positional command argument.
func workflowRunStepPositionalsWithRoot(root *cobra.Command, args []string) []string {
	positionals := make([]string, 0, len(args))
	command := root
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(positionals, args[i+1:]...)
		}
		if strings.HasPrefix(arg, "-") {
			if !strings.Contains(arg, "=") && workflowRunStepFlagConsumesValue(command, arg) && i+1 < len(args) {
				i++
			}
			continue
		}
		positionals = append(positionals, arg)
		if resolved, _, err := root.Find(positionals); err == nil && resolved != nil {
			command = resolved
		}
	}
	return positionals
}

func workflowRunStepFlagConsumesValue(command *cobra.Command, arg string) bool {
	if strings.HasPrefix(arg, "--") {
		name := strings.TrimPrefix(arg, "--")
		if flag := command.LocalFlags().Lookup(name); flag != nil {
			return flag.NoOptDefVal == ""
		}
		if flag := command.InheritedFlags().Lookup(name); flag != nil {
			return flag.NoOptDefVal == ""
		}
		return false
	}
	if len(arg) != 2 {
		return false
	}
	name := arg[1:]
	if flag := command.LocalFlags().ShorthandLookup(name); flag != nil {
		return flag.NoOptDefVal == ""
	}
	if flag := command.InheritedFlags().ShorthandLookup(name); flag != nil {
		return flag.NoOptDefVal == ""
	}
	return false
}

// workflowRunStepIsReadOnlyWithRoot reports whether a preview may run the step
// for real, because it changes nothing: not the library, not the local state,
// and not a local file. A step whose command carries mcp:read-only=true but
// also mcp:writes-files (an export, a report, a baseline), or that declares
// its own --dry-run flag, is not read-only here: the preview injects
// --dry-run into it, so the file it would write stays untouched.
func workflowRunStepIsReadOnlyWithRoot(root *cobra.Command, args []string) bool {
	command, _, err := root.Find(workflowRunStepPositionalsWithRoot(root, args))
	if err != nil || command == nil {
		return false
	}
	if command.LocalFlags().Lookup("dry-run") != nil {
		return false
	}
	for c := command; c != nil; c = c.Parent() {
		if commandWritesFiles(c) {
			return false
		}
	}
	for ; command != nil; command = command.Parent() {
		if readOnly, ok := command.Annotations["mcp:read-only"]; ok {
			return readOnly == "true"
		}
	}
	return false
}

// workflowRunNotPreviewableReason is the skip reason a preview records for a
// step whose command cannot preview.
const workflowRunNotPreviewableReason = "not previewable; runs only on apply"

// workflowRunStepRejectsDryRun reports whether the step's command is one the
// registry marks zotio:supports-dry-run=false: it rejects --dry-run, so a
// preview must skip it.
func workflowRunStepRejectsDryRun(root *cobra.Command, args []string) bool {
	command, _, err := root.Find(workflowRunStepPositionalsWithRoot(root, args))
	if err != nil || command == nil {
		return false
	}
	path := strings.TrimPrefix(command.CommandPath(), root.Name()+" ")
	return registryRejectsDryRun[path]
}

func workflowRunStepArgs(mode string, readOnly bool, args []string) []string {
	switch mode {
	case workflowRunModePreview:
		if !readOnly {
			return workflowRunStepInsertFlags(args, "--dry-run")
		}
	case workflowRunModeApply:
		return workflowRunStepInsertFlags(args, "--yes")
	}
	return args
}

// workflowRunStepInsertFlags inserts runner-owned flags before the first "--"
// argument terminator (or at the end when absent) so Cobra parses them as
// flags, not positionals, even when the step itself passes "--".
func workflowRunStepInsertFlags(args []string, flags ...string) []string {
	if len(flags) == 0 {
		return args
	}
	term := len(args)
	for i, a := range args {
		if a == "--" {
			term = i
			break
		}
	}
	out := make([]string, 0, len(args)+len(flags))
	out = append(out, args[:term]...)
	out = append(out, flags...)
	out = append(out, args[term:]...)
	return out
}

func workflowRunSpecSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type workflowRunCheckpoint struct {
	SchemaVersion int               `json:"schema_version"`
	RunID         string            `json:"run_id"`
	SpecSHA256    string            `json:"spec_sha256"`
	Vars          map[string]string `json:"vars,omitempty"`
	Group         string            `json:"group"`
	// GroupFromBase is workflowRunInvocation.GroupFromBase. A resume keeps it,
	// so the remaining steps reach the libraries the run was approved for.
	GroupFromBase bool `json:"group_from_base,omitempty"`
	// Config is the absolute --config path the steps inherited; empty for the
	// default configuration.
	Config string `json:"config,omitempty"`
	// Library is the users/<id> or groups/<id> library the run was approved
	// for; empty when it could not be identified offline, and in checkpoints
	// written before version 5.
	Library   string                      `json:"library,omitempty"`
	OwnerKind string                      `json:"owner_kind,omitempty"`
	Trigger   *workflowRunTrigger         `json:"trigger,omitempty"`
	Completed []workflowRunCheckpointStep `json:"completed"`
	// Done marks a run whose every step succeeded. Without a caller-owned run
	// ID the checkpoint file keeps it until the file is deleted, so a crash
	// between the last step and the delete cannot be mistaken for "no run
	// happened". Caller-owned runs record it in workflowRunCompletionPath.
	Done bool `json:"done,omitempty"`
}

// errWorkflowRunAlreadyCompleted reports that the requested run had already
// finished when it was started again. Nothing ran.
var errWorkflowRunAlreadyCompleted = errors.New("workflow run already completed")

// clearCompletedWorkflowRunCheckpoint deletes a completed run's leftover
// checkpoint and reports the run as already completed without running a step.
func clearCompletedWorkflowRunCheckpoint(path string, checkpoint workflowRunCheckpoint) (workflowRunReport, error) {
	report := workflowRunReport{OK: true, Mode: workflowRunModeApply, RunID: checkpoint.RunID}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return report, fmt.Errorf("remove completed workflow checkpoint %q: %w", path, err)
	}
	return report, fmt.Errorf("%w: run %s finished before an earlier invocation was interrupted; its checkpoint is cleared and no step ran again, so run the workflow again to start a new run", errWorkflowRunAlreadyCompleted, checkpoint.RunID)
}

func workflowRunTriggersEqual(left, right *workflowRunTrigger) bool {
	if left == nil || right == nil {
		return left == right
	}
	l, lerr := json.Marshal(left)
	r, rerr := json.Marshal(right)
	return lerr == nil && rerr == nil && bytes.Equal(l, r)
}

// workflowRunCompletionPath is where a caller-owned run
// records that it finished. It is keyed by run ID so another invocation of the
// same spec can neither overwrite nor delete it.
func workflowRunCompletionPath(specPath, runID string) string {
	return specPath + ".completed-" + runID + ".json"
}

// workflowRunCompleted reports whether run runID, started with a caller-owned
// run ID, recorded its completion. Callers use it after a crash to tell a
// finished run from one that never ran.
func workflowRunCompleted(specPath, runID, configPath string) (bool, error) {
	path := workflowRunCompletionPath(specPath, runID)
	record, err := readWorkflowRunCheckpoint(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !record.Done || record.RunID != runID {
		return false, nil
	}
	// A watcher or tail of another library sharing this home and spec must
	// not take this run as its own: the record is left for its library.
	if err := requireWorkflowRunActiveLibrary("workflow completion record", path, record.Library, configPath); err != nil {
		return false, err
	}
	return true, nil
}

// requireWorkflowRunActiveLibrary refuses an artifact recorded for a proven
// different library than the active one (the library tail or watch targets
// with its own configPath and group)
// before it is acknowledged or removed. An artifact without a library, or an
// active library zotio cannot tell offline, is handled as before.
func requireWorkflowRunActiveLibrary(what, path, recorded, configPath string) error {
	if recorded == "" {
		return nil
	}
	current, err := explicitLibraryIdentityFor(configPath, activeGroupIDLocked())
	if err != nil {
		return err
	}
	if current != "" && current != recorded {
		return usageErr(fmt.Errorf("%s %q belongs to library %s, but this command targets library %s, so it is left untouched; acknowledge it from a watch or tail of %s", what, path, recorded, current, recorded))
	}
	return nil
}

// workflowRunWarningOutput receives the warnings of a trigger acknowledgement,
// which runs inside tail or watch with no report of its own.
var workflowRunWarningOutput io.Writer = os.Stderr

// workflowRunUnconfirmedAcknowledgement is the warning for acknowledging run
// runID when its completion record names a library and the active one is
// unknown: nothing proves it is this command's run, nor that it is not.
func workflowRunUnconfirmedAcknowledgement(specPath, runID, configPath string) string {
	path := workflowRunCompletionPath(specPath, runID)
	record, err := readWorkflowRunCheckpoint(path)
	if err != nil || record.Library == "" {
		return ""
	}
	if current, err := explicitLibraryIdentityFor(configPath, activeGroupIDLocked()); err != nil || current != "" {
		return ""
	}
	return fmt.Sprintf("workflow completion record %q belongs to library %s, but zotio cannot tell which library this command targets; the run is acknowledged as this command's", path, record.Library)
}

// errWorkflowRunIncomplete reports that a run's checkpoint is still on disk
// without a completion record: the applied run was interrupted or failed and
// has steps left, so its caller must not acknowledge it.
var errWorkflowRunIncomplete = errors.New("workflow run is incomplete")

// Do not add later changes to a trigger while its checkpoint is outstanding.
// Resuming acknowledges only the changes that started the checkpointed run.
// An unreadable candidate is refused rather than taken as absent.
func refuseIncompleteWorkflowRun(specPath, runID string) error {
	for _, path := range workflowRunOwnedCheckpointPaths(specPath) {
		checkpoint, err := readWorkflowRunCheckpoint(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if checkpoint.RunID == runID {
			return incompleteWorkflowRunError(path, runID)
		}
	}
	return nil
}

func incompleteWorkflowRunError(path, runID string) error {
	return fmt.Errorf("%w: run %s still has its checkpoint %q without a completion record; resume it with `workflow run --yes --resume` or reconcile completed writes before deleting the checkpoint to start over", errWorkflowRunIncomplete, runID, path)
}

// settleWorkflowRunCheckpoint makes the absence of run runID's checkpoint
// durable. A crash between recording a run's completion and removing its
// checkpoint leaves an orphan that every later run would reject as an
// interrupted run, and the run's own unlink was never directory-synced, so the
// directory is synced even when the file is already gone. The checkpoint is
// deleted only when the completion record proves the run finished and both
// belong to the active library; a matching checkpoint with no completion
// record is an unfinished run and is kept, with errWorkflowRunIncomplete.
// Another run's checkpoint is left alone.
func settleWorkflowRunCheckpoint(specPath, runID, configPath string) error {
	paths := workflowRunOwnedCheckpointPaths(specPath)
	for _, path := range paths {
		checkpoint, err := readWorkflowRunCheckpoint(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return err
		case checkpoint.RunID == runID:
			if err := requireWorkflowRunActiveLibrary("workflow checkpoint", path, checkpoint.Library, configPath); err != nil {
				return err
			}
			completed, err := workflowRunCompleted(specPath, runID, configPath)
			if err != nil {
				return err
			}
			if !completed {
				return incompleteWorkflowRunError(path, runID)
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove workflow checkpoint %q: %w", path, err)
			}
		}
	}
	// Every candidate lives beside the spec, in one directory.
	if err := workflowRunSyncDir(filepath.Dir(paths[0])); err != nil {
		return fmt.Errorf("sync workflow checkpoint directory %q: %w", filepath.Dir(paths[0]), err)
	}
	return nil
}

// acknowledgeWorkflowRun is the one ordered way a caller that owns a run's
// acknowledgement (tail, watch) retires it. Each step is durable before the
// next, and the completion record, the only proof the run finished, goes last:
//
//  1. remove the run's own leftover checkpoint, only if the completion record
//     proves the run finished, and sync its directory even when the file is
//     already gone, so no orphan is left for later runs to reject and the
//     run's own unlink is durable;
//  2. clearMarker, which removes the caller's owed marker and syncs it;
//  3. remove the completion record.
//
// A failure in step 1 or 2 returns err with the completion record intact, so a
// later call finishes the job without replaying the workflow. A run whose
// checkpoint has no completion record is unfinished: step 1 fails with
// errWorkflowRunIncomplete and both the checkpoint and the marker stay. A failure in step
// 3 comes back as releaseErr: the run is already acknowledged and the record is
// harmless.
func acknowledgeWorkflowRun(specPath, runID, configPath string, clearMarker func() error) (releaseErr, err error) {
	if runID == "" {
		return nil, clearMarker()
	}
	// The record of another library's run is not this caller's to retire.
	if _, err := workflowRunCompleted(specPath, runID, configPath); err != nil {
		return nil, err
	}
	if warning := workflowRunUnconfirmedAcknowledgement(specPath, runID, configPath); warning != "" {
		fmt.Fprintf(workflowRunWarningOutput, "warning: %s\n", warning)
	}
	if err := settleWorkflowRunCheckpoint(specPath, runID, configPath); err != nil {
		return nil, err
	}
	if err := clearMarker(); err != nil {
		return nil, err
	}
	path := workflowRunCompletionPath(specPath, runID)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove workflow completion record %q: %w", path, err), nil
	}
	return nil, nil
}

type workflowRunCheckpointStep struct {
	Index  int    `json:"index"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status"`
	Output string `json:"output"`
	// Target is the library the step ran against, with the selectors that
	// chose it; absent for a step that did not run or whose target the
	// checkpoint cannot know.
	Target *workflowRunStepTarget `json:"target,omitempty"`
}

// workflowRunStepTarget is a step's effective library: its last --group and
// --config (after the runner's own --group), and the library they explicitly
// named when the step ran ("" when no selector names one).
type workflowRunStepTarget struct {
	Group   string `json:"group,omitempty"`
	Config  string `json:"config,omitempty"`
	Library string `json:"library,omitempty"`
	// Profile is the step's --profile when that, and not a --group of the
	// step, decided between its stored group and the inherited one.
	Profile string `json:"profile,omitempty"`
}

// workflowRunStepFlagValue returns the last value a step's arguments give to a
// value-taking root flag, or "" when they do not set it.
func workflowRunStepFlagValue(args []string, flag string) string {
	value := ""
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		name, inline, isInline := strings.Cut(args[i], "=")
		switch {
		case name != flag:
		case isInline:
			value = inline
		case i+1 < len(args):
			i++
			value = args[i]
		}
	}
	return value
}

// workflowRunStepSetsConfig reports whether a step chooses its own
// configuration, also with an empty --config=. The command parses the
// arguments in a tree of its own, because only its flag definitions tell
// --config from the value of another flag. Arguments it cannot parse choose
// nothing: the step fails on them.
func workflowRunStepSetsConfig(newRoot func() *cobra.Command, args []string) bool {
	defer snapshotCLIGlobals()()
	command, rest, err := newRoot().Find(args)
	if err != nil || command.ParseFlags(rest) != nil {
		return false
	}
	return command.Flags().Changed("config")
}

// workflowRunStepProfileGroup returns the group stored in the profile a step
// names with --profile. An unknown profile is left to the step to report.
func workflowRunStepProfileGroup(args []string) (string, error) {
	name := workflowRunStepFlagValue(args, "--profile")
	if name == "" {
		return "", nil
	}
	profile, err := GetProfile(name)
	if err != nil || profile == nil {
		return "", err
	}
	return strings.TrimSpace(profile.Values["group"]), nil
}

// workflowRunStepTargetFor reads the selectors a step's final argument vector
// sets. The runner puts the group of a step's --profile there, and a profile
// never sets --config. An invalid group names no library and returns nil
// (unknown).
func workflowRunStepTargetFor(args []string) *workflowRunStepTarget {
	target := &workflowRunStepTarget{
		Group:  workflowRunStepFlagValue(args, "--group"),
		Config: workflowRunStepFlagValue(args, "--config"),
	}
	if target.Group != "" {
		if target.Group = canonicalGroupID(target.Group); target.Group == "" {
			return nil
		}
	}
	// Read once, before the step runs: a step that changes its configuration
	// does not relabel the writes it made.
	if library, err := explicitLibraryIdentityFor(target.Config, target.Group); err == nil {
		target.Library = library
	}
	return target
}

// requireWorkflowRunStepTargets refuses a resume, before any step runs, when a
// step whose output it reuses recorded a library its selectors now prove to be
// another. A library zotio cannot derive again offline is used as recorded,
// with a warning.
func requireWorkflowRunStepTargets(path string, completed []workflowRunCheckpointStep, steps []workflowRunStepSpec, run workflowRunExecution) ([]string, error) {
	var warnings []string
	for _, step := range completed {
		args := steps[step.Index-1].Args
		if err := requireWorkflowRunStepProfileGroup(path, step, args, run.inheritedGroup(RootCmd, args)); err != nil {
			return nil, err
		}
		if step.Target == nil || step.Target.Library == "" || step.Status == "failed" || step.Status == "blocked" {
			continue
		}
		current, err := explicitLibraryIdentityFor(step.Target.Config, step.Target.Group)
		if err != nil {
			return nil, err
		}
		switch {
		case current == "":
			warnings = append(warnings, fmt.Sprintf("workflow checkpoint %q records step %d as run against library %s, which zotio cannot confirm offline; its output is reused as recorded", path, step.Index, step.Target.Library))
		case current != step.Target.Library:
			return nil, usageErr(fmt.Errorf("workflow checkpoint %q records step %d as run against library %s, but that step now targets library %s; resume with the account the run was approved for, or reconcile its writes and delete the checkpoint to start over", path, step.Index, step.Target.Library, current))
		}
	}
	return warnings, nil
}

// requireWorkflowRunStepProfileGroup refuses a resume when the profile of a step
// whose output it reuses selects another group now than when the step ran: the
// remaining steps would write to another library. Before zotio recorded the
// profile, a step ignored its group and ran against the inherited one.
func requireWorkflowRunStepProfileGroup(path string, step workflowRunCheckpointStep, args []string, inherited string) error {
	if step.Status != "ok" {
		return nil
	}
	ran, name := canonicalGroupID(inherited), ""
	if step.Target != nil {
		ran, name = step.Target.Group, step.Target.Profile
		if inherits := canonicalGroupID(inherited); ran == "" && inherits != "" && step.Target.Library == "groups/"+inherits {
			ran = inherits // An earlier version left the base URL to name it.
		}
	} else if workflowRunStepFlagValue(args, "--group") == "" {
		name = workflowRunStepFlagValue(args, "--profile")
	}
	if name == "" {
		return nil
	}
	group, err := workflowRunStepProfileGroup([]string{"--profile", name})
	if err != nil {
		return err
	}
	if group == "" {
		group = inherited
	}
	if canonicalGroupID(group) == ran {
		return nil
	}
	return usageErr(fmt.Errorf("workflow checkpoint %q records step %d as run against %s, but its --profile %s now selects %s; restore the profile, or reconcile the step's writes and delete the checkpoint to start over", path, step.Index, describeWorkflowRunScope(ran), name, describeWorkflowRunScope(group)))
}

type workflowRunExecution struct {
	Mode             string
	RunID            string
	Vars             map[string]string
	Agent            bool
	NoInput          bool
	AllowDestructive bool
	Completed        []workflowRunCheckpointStep
	Checkpoint       *workflowRunCheckpoint
	CheckpointPath   string
	Trigger          *workflowRunTrigger
	Group            string
	GroupFromBase    bool
	Config           string
	MaxChanges       *int
}

// inheritedGroup is the group a step with these arguments gets from the run. A
// group that only the run's base URL names belongs to the run's configuration:
// steps are pinned to it, so a later change of that URL cannot split a run, but
// a step with its own --config reaches the library of that configuration.
func (e workflowRunExecution) inheritedGroup(newRoot func() *cobra.Command, args []string) string {
	if e.GroupFromBase && workflowRunStepSetsConfig(newRoot, args) {
		return ""
	}
	return e.Group
}

// workflowRunMaxChanges is the --max-changes value a workflow invocation sets,
// or nil when it leaves the default.
func workflowRunMaxChanges(flags *rootFlags) *int {
	if flags.maxChanges < 0 {
		return nil
	}
	limit := flags.maxChanges
	return &limit
}

// workflowRunCheckpointPath is the personal library's checkpoint sidecar, the
// one path every run used before groups had their own.
func workflowRunCheckpointPath(specPath string) string {
	return specPath + ".checkpoint.json"
}

// workflowRunScopedCheckpointPath is the checkpoint sidecar of the library a
// run targets. A group has its own file, so an interrupted or completed run of
// one library never stands in the way of the same spec for another, and a
// group run never overwrites the personal file. The path is keyed by the group
// selector rather than the full library identity because it must stay stable
// for the whole run: a personal run's first write can learn and cache the
// user ID, and the resume must still find the file. It matches the watch
// owed marker, which is keyed by the group's mirror. The recorded library
// separates two personal accounts that share the file. Like every sibling
// checkpoint (ADR-0005), it is published under the installation writer lock.
func workflowRunScopedCheckpointPath(specPath, group string) string {
	if group == "" {
		return workflowRunCheckpointPath(specPath)
	}
	// --group 042 and --group 42 are one library and one checkpoint.
	return specPath + ".group-" + canonicalGroupID(group) + ".checkpoint.json"
}

// workflowRunOwnedCheckpointPaths lists where a run of the active library can
// have left its checkpoint: its own file, then, for a group, the personal file
// an earlier version used for every library. Callers match by run ID, so a
// candidate of another library is never touched.
func workflowRunOwnedCheckpointPaths(specPath string) []string {
	if group := activeGroupIDLocked(); group != "" {
		return []string{workflowRunScopedCheckpointPath(specPath, group), workflowRunCheckpointPath(specPath)}
	}
	return []string{workflowRunCheckpointPath(specPath)}
}

func describeWorkflowRunScope(group string) string {
	if group == "" {
		return "the personal library"
	}
	return "group " + canonicalGroupID(group)
}

// requireWorkflowRunCheckpointLibrary refuses a checkpoint of a proven
// different library before it is resumed, cleared, or reported as a completed
// run. group is the run's canonical group; current is the library it targets
// ("" when zotio cannot tell offline: the checkpoint is then used as recorded,
// with the returned warning). A checkpoint without a library predates the
// field: one that records a group is that group's run, and is accepted only
// by a run for the same group.
func requireWorkflowRunCheckpointLibrary(path string, checkpoint workflowRunCheckpoint, group, current string) (string, error) {
	recordedGroup := canonicalGroupID(checkpoint.Group)
	switch {
	case checkpoint.Library != "" && current == "":
		return fmt.Sprintf("workflow checkpoint %q records library %s, which zotio cannot confirm offline; it is used as recorded", path, checkpoint.Library), nil
	case checkpoint.Library != "" && checkpoint.Library != current:
		return "", usageErr(fmt.Errorf("workflow checkpoint %q belongs to library %s, but this run targets library %s, so it is neither resumed nor cleared; run the workflow against %s to resume or acknowledge it", path, checkpoint.Library, current, checkpoint.Library))
	case checkpoint.Library != "":
		return "", nil
	case checkpoint.SchemaVersion >= workflowRunGroupCheckpointVersion && recordedGroup != group:
		return "", legacyGroupWorkflowRunCheckpointErr(path, checkpoint.Group, group)
	}
	return "", nil
}

// migrateLegacyGroupWorkflowRunCheckpoint moves an earlier version's
// checkpoint of this group from the shared file to the group's own, so the
// run resumes or acknowledges it there. Before version 4 a checkpoint records
// no group: a completed one is acknowledged as this group's run, as before
// (the returned warning says so), while an unfinished one may be another
// library's run and is not resumed beside. A missing shared file is no
// checkpoint; one that cannot be read is refused (exit 9) rather than taken
// as absent. A run that reached the group through the base URL used the shared
// file too, and records the group as its library. Before version 7 it could
// also record neither (a base URL such as /groups/0222), like a personal run on
// the desktop base: such a checkpoint stops a group run until it is settled.
func migrateLegacyGroupWorkflowRunCheckpoint(specPath, group string) (string, error) {
	if group == "" {
		return "", nil
	}
	path := workflowRunCheckpointPath(specPath)
	checkpoint, err := readWorkflowRunCheckpoint(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", unreadableWorkflowRunCheckpointErr(path, err)
	}
	if checkpoint.Library != "" && checkpoint.Library != "groups/"+group {
		return "", nil
	}
	warning := ""
	switch {
	case checkpoint.SchemaVersion < workflowRunGroupCheckpointVersion && !checkpoint.Done:
		return "", fmt.Errorf("workflow checkpoint %q is from an earlier zotio version and records no group, so it may be this group's unfinished run; either resume it with that earlier zotio version and --group %s, or reconcile the writes of its completed steps by hand, or delete %q (after reconciling, or if its run finished) and run the workflow again", path, group, path)
	case checkpoint.SchemaVersion < workflowRunGroupCheckpointVersion:
		warning = fmt.Sprintf("workflow checkpoint %q is from an earlier zotio version and records no group; its completed run is taken as this group's", path)
	case checkpoint.Group == "" && checkpoint.Library == "" && checkpoint.SchemaVersion < workflowRunScopeCheckpointVersion:
		return "", preconditionErr(fmt.Errorf("workflow checkpoint %q is from an earlier zotio version and records no library, so it may be a run of group %s; if it is a run of the personal library, finish it there first (workflow run with the personal base URL, no group, and --yes --resume); otherwise reconcile the writes of its completed steps by hand and delete it; then run the workflow again", path, group))
	case canonicalGroupID(checkpoint.Group) != group:
		return "", nil
	}
	scoped := workflowRunScopedCheckpointPath(specPath, group)
	if _, err := os.Stat(scoped); err == nil {
		return "", fmt.Errorf("workflow checkpoints %q and %q both record a run of group %s; reconcile the writes of their completed steps and delete the one you do not resume", path, scoped, group)
	}
	if err := os.Rename(path, scoped); err != nil {
		return "", fmt.Errorf("move workflow checkpoint %q to %q: %w", path, scoped, err)
	}
	if err := workflowRunSyncDir(filepath.Dir(scoped)); err != nil {
		return "", fmt.Errorf("sync workflow checkpoint directory %q: %w", filepath.Dir(scoped), err)
	}
	return warning, nil
}

// legacyGroupWorkflowRunCheckpointErr refuses an earlier version's checkpoint
// that records another library's group (exit 2).
func legacyGroupWorkflowRunCheckpointErr(path, recordedGroup, group string) error {
	return usageErr(fmt.Errorf("workflow checkpoint %q is from an earlier zotio version and records the run of %s, not of %s, so this run neither resumes nor clears it; either resume it with --group %s, or reconcile the writes of its completed steps by hand, or delete %q (after reconciling, or if its run finished) and run the workflow again", path, describeWorkflowRunScope(recordedGroup), describeWorkflowRunScope(group), recordedGroup, path))
}

// unreadableWorkflowRunCheckpointErr refuses a checkpoint that cannot be read
// or parsed: it may record an unfinished run, so a fresh run must not repeat
// its completed writes beside it.
func unreadableWorkflowRunCheckpointErr(path string, err error) error {
	return preconditionErr(fmt.Errorf("cannot read workflow checkpoint %q (%w), so zotio cannot tell whether it records an unfinished run; repair it, or reconcile the writes of its completed steps and delete it to start over", path, err))
}

func workflowRunCheckpointExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("stat workflow checkpoint %q: %w", path, err)
}

func readWorkflowRunCheckpoint(path string) (workflowRunCheckpoint, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G703: the checkpoint path is the user's own.
	if err != nil {
		return workflowRunCheckpoint{}, fmt.Errorf("read workflow checkpoint %q: %w", path, err)
	}
	var header struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return workflowRunCheckpoint{}, fmt.Errorf("parse workflow checkpoint %q: %w", path, err)
	}
	if header.SchemaVersion < workflowRunOldestCompletionVersion || header.SchemaVersion > workflowRunCheckpointSchemaVersion {
		return workflowRunCheckpoint{SchemaVersion: header.SchemaVersion}, nil
	}
	var checkpoint workflowRunCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil {
		return workflowRunCheckpoint{}, fmt.Errorf("parse workflow checkpoint %q: %w", path, err)
	}
	if group, ok := strings.CutPrefix(checkpoint.Library, "groups/"); ok && checkpoint.Group == "" {
		// An earlier version recorded only the library of a run whose group
		// the base URL named.
		checkpoint.Group, checkpoint.GroupFromBase = group, true
		checkpoint.SchemaVersion = workflowRunCheckpointSchemaVersion
	}
	return checkpoint, nil
}

var workflowRunSyncDir = cliutil.SyncDir

func writeWorkflowRunCheckpoint(path string, checkpoint workflowRunCheckpoint) error {
	if checkpoint.Completed == nil {
		checkpoint.Completed = make([]workflowRunCheckpointStep, 0)
	}
	data, err := json.MarshalIndent(checkpoint, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal workflow checkpoint: %w", err)
	}
	data = append(data, '\n')

	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary workflow checkpoint in %q: %w", filepath.Dir(path), err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = temp.Close()
		}
		_ = os.Remove(temp.Name())
	}()
	if err := temp.Chmod(0o600); err != nil {
		return fmt.Errorf("set workflow checkpoint permissions: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		return fmt.Errorf("write temporary workflow checkpoint: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary workflow checkpoint: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary workflow checkpoint: %w", err)
	}
	closed = true
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("replace workflow checkpoint %q: %w", path, err)
	}
	if err := workflowRunSyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync workflow checkpoint directory %q: %w", filepath.Dir(path), err)
	}
	return nil
}

func validateWorkflowRunCheckpoint(checkpoint workflowRunCheckpoint, specSHA256, path string, stepCount int, vars map[string]string) ([]workflowRunCheckpointStep, error) {
	if checkpoint.SchemaVersion < workflowRunGroupCheckpointVersion || checkpoint.SchemaVersion > workflowRunCheckpointSchemaVersion {
		return nil, fmt.Errorf("workflow checkpoint %q has unsupported schema version %d; reconcile completed writes before deleting the checkpoint to start over", path, checkpoint.SchemaVersion)
	}
	if checkpoint.RunID == "" {
		return nil, fmt.Errorf("workflow checkpoint %q has no run_id", path)
	}
	if checkpoint.SpecSHA256 != specSHA256 {
		return nil, fmt.Errorf("workflow spec changed since the checkpoint; delete %q to start over", path)
	}
	if !workflowRunVarsEqual(checkpoint.Vars, vars) {
		return nil, fmt.Errorf("workflow checkpoint %q was approved with different variables; delete the checkpoint to start over", path)
	}

	seen := make(map[int]struct{}, len(checkpoint.Completed))
	completed := make([]workflowRunCheckpointStep, 0, len(checkpoint.Completed))
	for _, step := range checkpoint.Completed {
		if step.Index < 1 || step.Index > stepCount {
			return nil, fmt.Errorf("workflow checkpoint %q has invalid completed step %d", path, step.Index)
		}
		if _, exists := seen[step.Index]; exists {
			return nil, fmt.Errorf("workflow checkpoint %q has invalid completed step %d", path, step.Index)
		}
		seen[step.Index] = struct{}{}
		if step.Status == "in_progress" {
			return nil, fmt.Errorf("workflow checkpoint %q records step %d (%q) as in progress; inspect or reconcile that step before resuming, or delete %q to start over", path, step.Index, step.Name, path)
		}
		completed = append(completed, step)
	}
	return completed, nil
}

func workflowRunVarsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for name, leftValue := range left {
		if rightValue, exists := right[name]; !exists || rightValue != leftValue {
			return false
		}
	}
	return true
}

func executeWorkflowRunSpecWithRunID(ctx context.Context, spec workflowRunSpec, execution workflowRunExecution) (workflowRunReport, error) {
	previousRunID := activeWorkflowRunID
	activeWorkflowRunID = execution.RunID
	defer func() {
		activeWorkflowRunID = previousRunID
	}()
	return executeWorkflowRunSpecWithOptions(ctx, spec, execution)
}

type workflowRunStepResult struct {
	Status         string
	OriginalStatus string
	Output         string
}

func executeWorkflowRunSpecWithOptions(ctx context.Context, spec workflowRunSpec, execution workflowRunExecution) (workflowRunReport, error) {
	return executeWorkflowRunSpecWithRootFactory(ctx, spec, execution, RootCmd)
}

func executeWorkflowRunSpecWithRootFactory(ctx context.Context, spec workflowRunSpec, execution workflowRunExecution, newRoot func() *cobra.Command) (workflowRunReport, error) {
	report := workflowRunReport{
		Steps: make([]workflowRunStepReport, 0, len(spec.Steps)),
		OK:    true,
		Mode:  execution.Mode,
		RunID: execution.RunID,
	}
	if execution.Mode == workflowRunModeApply {
		if err := workflowRunDestructiveConsent(spec, execution.AllowDestructive); err != nil {
			report.OK = false
			return report, err
		}
	}
	resolvedVars := execution.Vars
	if resolvedVars == nil {
		resolvedVars = cloneWorkflowRunVars(spec.Vars)
	}
	completedByIndex := make(map[int]workflowRunCheckpointStep, len(execution.Completed))
	stepResults := make(map[string]workflowRunStepResult, len(execution.Completed))
	for _, completed := range execution.Completed {
		// "blocked" is a failed run with confirmed applied sub-operations: the
		// step must not replay automatically, so it behaves like "failed" for
		// retry selection and halts a --resume with its checkpointed output.
		if completed.Status != "failed" && completed.Status != "blocked" {
			completedByIndex[completed.Index] = completed
		}
		if completed.Index < 1 || completed.Index > len(spec.Steps) {
			continue
		}
		name := spec.Steps[completed.Index-1].Name
		if name == "" {
			name = completed.Name
		}
		workflowRunRememberStepResult(stepResults, name, completed.Status, completed.Output)
	}
	dropStaleWorkflowRunSkips(spec, completedByIndex)

	triggerDocument, err := workflowRunTriggerDocument(execution.Trigger)
	if err != nil {
		return report, err
	}

	stopped := false
	var executionErr error
	// skipStep records a step that deliberately does not run. It is ok and
	// checkpointed, so --resume does not run it, and its output stays
	// unavailable to later steps.
	skipStep := func(stepReport workflowRunStepReport, reason string) {
		stepReport.OK = true
		stepReport.Status = "skipped"
		stepReport.Reason = reason
		if err := checkpointWorkflowRunStep(execution, stepReport.Index, stepReport.Name, stepReport.Status, stepReport.Output, nil); err != nil {
			stepReport.OK = false
			stepReport.Status = "failed"
			stepReport.Reason = ""
			stepReport.Error = err.Error()
			report.OK = false
			stopped = true
			executionErr = err
		} else {
			completedByIndex[stepReport.Index] = workflowRunCheckpointStep{
				Index:  stepReport.Index,
				Name:   stepReport.Name,
				Status: stepReport.Status,
				Output: stepReport.Output,
			}
		}
		workflowRunRememberStepResult(stepResults, stepReport.Name, stepReport.Status, stepReport.Output)
		report.Steps = append(report.Steps, stepReport)
	}
	for i, step := range spec.Steps {
		stepReport := workflowRunStepReport{
			Index:       i + 1,
			Name:        step.Name,
			Args:        append([]string(nil), step.Args...),
			Status:      "not_attempted",
			Destructive: workflowRunStepDeclaresDestructive(step.Args),
		}
		// Cancellation stops the whole workflow, even with continue_on_error.
		// Do not checkpoint a step as in_progress if it never starts.
		if !stopped && ctx.Err() != nil {
			stopped = true
			executionErr = ctx.Err()
		}
		if stopped {
			report.OK = false
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		if completed, exists := completedByIndex[stepReport.Index]; exists {
			stepReport.OK = true
			stepReport.Status = "skipped"
			stepReport.Reason = "resume"
			stepReport.Output = capWorkflowRunOutput(completed.Output)
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		// A "blocked" step already applied part of its batch and refused an
		// automatic replay: surface the checkpointed refusal instead of
		// re-executing the step and duplicating the confirmed items.
		for _, completed := range execution.Completed {
			if completed.Index != stepReport.Index || completed.Status != "blocked" {
				continue
			}
			stepReport.Status = "failed"
			stepReport.Output = capWorkflowRunOutput(completed.Output)
			stepReport.Error = fmt.Sprintf("refusing automatic resume of step %d: the checkpoint records creates that Zotero applied or may have applied; reconcile them in Zotero before starting a new run (checkpoint %q)", stepReport.Index, execution.CheckpointPath)
			report.OK = false
			stopped = true
			executionErr = fmt.Errorf("%s", stepReport.Error)
			break
		}
		if stopped {
			workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		if step.When != nil {
			actual := "not_attempted"
			if result, exists := stepResults[step.When.Step]; exists {
				actual = result.Status
			}
			if actual != step.When.Is {
				skipStep(stepReport, fmt.Sprintf("when: %s is %s, want %s", step.When.Step, actual, step.When.Is))
				continue
			}
		}

		resolvedArgs, err := substituteWorkflowRunStepArgs(step.Args, resolvedVars, stepResults, triggerDocument)
		if err != nil {
			stepReport.Status = "failed"
			stepReport.Error = err.Error()
			report.OK = false
			if !spec.ContinueOnError {
				stopped = true
			}
			workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		if err := validateWorkflowRunResolvedStepArgs(newRoot(), stepReport.Index, step.Args, resolvedArgs); err != nil {
			stepReport.Status = "failed"
			stepReport.Error = err.Error()
			report.OK = false
			if !spec.ContinueOnError {
				stopped = true
			}
			workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		stepReport.Args = resolvedArgs

		// A selection that yields no values skips the step: an empty list
		// piped into --keys-from - must never reach the command.
		stdin, emptySelection, err := workflowRunStepStdin(step, stepResults, triggerDocument)
		if err != nil {
			stepReport.Status = "failed"
			stepReport.Error = err.Error()
			report.OK = false
			if !spec.ContinueOnError {
				stopped = true
			}
			workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
			report.Steps = append(report.Steps, stepReport)
			continue
		}
		if emptySelection != "" {
			skipStep(stepReport, emptySelection)
			continue
		}

		root := newRoot()
		if execution.Mode == workflowRunModePreview && workflowRunStepRejectsDryRun(root, resolvedArgs) {
			// A step that cannot preview (sync, watch, init) neither runs
			// for real nor gets --dry-run, which it rejects with exit 2.
			skipStep(stepReport, workflowRunNotPreviewableReason)
			continue
		}
		args := workflowRunStepArgs(execution.Mode, workflowRunStepIsReadOnlyWithRoot(root, resolvedArgs), resolvedArgs)
		args = workflowRunStepAppendRuntimeFlags(args, execution.Agent, execution.NoInput)
		profile := ""
		if root.PersistentFlags().Lookup("group") != nil {
			// Prepend even the empty default to suppress ZOTERO_GROUP. A step's
			// explicit --group comes later, so it still wins. The prepended
			// flag also outranks a profile, so a group stored in the step's own
			// --profile takes the place of the inherited one here.
			group, err := workflowRunStepProfileGroup(args)
			if err != nil {
				stepReport.Status = "failed"
				stepReport.Error = err.Error()
				report.OK = false
				if !spec.ContinueOnError {
					stopped = true
				}
				workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
				report.Steps = append(report.Steps, stepReport)
				continue
			}
			if group == "" {
				group = execution.inheritedGroup(newRoot, args)
			}
			if workflowRunStepFlagValue(args, "--group") == "" {
				profile = workflowRunStepFlagValue(args, "--profile")
			}
			args = append([]string{"--group=" + group}, args...)
		}
		if execution.Config != "" && root.PersistentFlags().Lookup("config") != nil {
			args = append([]string{"--config=" + execution.Config}, args...)
		}
		// The step's own library, recorded with every checkpoint of it.
		target := workflowRunStepTargetFor(args)
		if target != nil {
			target.Profile = profile
		}
		if execution.Mode == workflowRunModeApply {
			if err := checkpointWorkflowRunStep(execution, stepReport.Index, stepReport.Name, "in_progress", "", target); err != nil {
				stepReport.Status = "failed"
				stepReport.Error = err.Error()
				report.OK = false
				stopped = true
				executionErr = err
				workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, stepReport.Output)
				report.Steps = append(report.Steps, stepReport)
				continue
			}
		}

		stepCtx, evidence := withWorkflowRunStep(ctx, execution)
		output, stderr, err := executeWorkflowRunStepWithRoot(stepCtx, root, args, stdin)
		// The target was recorded from the selectors read before the step
		// ran; a step that changes them does not relabel its own writes.
		stepReport.Output = capWorkflowRunOutput(output)
		stepReport.Reason = evidence.withheldDeliverReason()
		stepReport.Plan = evidence.destructivePlan()
		stepReport.ops = evidence.plannedOps()
		stepReport.Destructive = stepReport.Destructive || len(stepReport.Plan) > 0
		if stepReport.Destructive {
			label := step.Name
			if label == "" {
				label = strconv.Itoa(stepReport.Index)
			}
			report.DestructiveSteps = append(report.DestructiveSteps, label)
		}
		if err != nil {
			stepReport.Status = "failed"
			stepReport.Error = workflowRunStepExecutionError(err, stderr)
			report.OK = false
			// A failed step can still create objects. Use each operation's
			// result, not stdout, so --quiet cannot hide a confirmed create.
			if partial := evidence.committedCreateOutcomes(); partial != "" {
				refusal := fmt.Sprintf("refusing automatic resume of step %d: it already applied or may have applied %s; reconcile those creates in Zotero before starting a new run", stepReport.Index, partial)
				stepReport.Error = fmt.Sprintf("%s: %s", refusal, stepReport.Error)
				if checkpointErr := checkpointWorkflowRunStep(execution, stepReport.Index, stepReport.Name, "blocked", output, target); checkpointErr != nil {
					stepReport.Error = fmt.Sprintf("%s; %v", stepReport.Error, checkpointErr)
					stopped = true
					executionErr = checkpointErr
				} else {
					stopped = true
					executionErr = fmt.Errorf("%s", refusal)
				}
			} else if checkpointErr := checkpointWorkflowRunStep(execution, stepReport.Index, stepReport.Name, stepReport.Status, output, target); checkpointErr != nil {
				stepReport.Error = fmt.Sprintf("%s; %v", stepReport.Error, checkpointErr)
				stopped = true
				executionErr = checkpointErr
			}
			if !spec.ContinueOnError {
				stopped = true
			}
		} else {
			stepReport.OK = true
			stepReport.Status = "ok"
			if err := checkpointWorkflowRunStep(execution, stepReport.Index, stepReport.Name, stepReport.Status, output, target); err != nil {
				stepReport.OK = false
				stepReport.Status = "failed"
				stepReport.Error = err.Error()
				report.OK = false
				stopped = true
				executionErr = err
			} else {
				completedByIndex[stepReport.Index] = workflowRunCheckpointStep{
					Index:  stepReport.Index,
					Name:   stepReport.Name,
					Status: stepReport.Status,
					Output: output,
				}
			}
		}
		workflowRunRememberStepResult(stepResults, step.Name, stepReport.Status, output)
		report.Steps = append(report.Steps, stepReport)
	}

	return report, executionErr
}

type workflowRunEvidenceKey struct{}

// workflowRunCreateEvidence collects the applied counts a step's mutation runs
// reported. It is the typed outcome of the step, independent of what the step
// rendered: --quiet, --select or --csv change stdout but not the engine's
// result, and a replay decision resting on stdout would read "nothing printed"
// as "nothing committed".
type workflowRunCreateEvidence struct {
	mu      sync.Mutex
	applied map[string]int
	unknown map[string]int
	plan    []mutation.Op

	maxChanges *int
	ops        []mutation.Op // the planned operations of the step that change something

	preview         bool
	withheldDeliver string // scheme of the --deliver sink a preview withheld
}

// workflowRunStepFrom returns the enclosing workflow step's collector, or nil
// for a command that is not a workflow step.
func workflowRunStepFrom(ctx context.Context) *workflowRunCreateEvidence {
	if ctx == nil {
		return nil
	}
	evidence, _ := ctx.Value(workflowRunEvidenceKey{}).(*workflowRunCreateEvidence)
	return evidence
}

// capMaxChanges returns the tighter of the step's --max-changes and the run's.
// A negative value is an unset flag.
func (e *workflowRunCreateEvidence) capMaxChanges(own int) int {
	if e == nil || e.maxChanges == nil || (own >= 0 && own <= *e.maxChanges) {
		return own
	}
	return *e.maxChanges
}

// plannedOps returns the operations of every mutation of the step that would
// change something.
func (e *workflowRunCreateEvidence) plannedOps() []mutation.Op {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ops
}

// withWorkflowRunStep returns a context that makes runMutation report each
// run's applied count to the returned collector, and that carries the run's
// --max-changes cap and preview mode to the step's root pre-run.
func withWorkflowRunStep(ctx context.Context, execution workflowRunExecution) (context.Context, *workflowRunCreateEvidence) {
	if ctx == nil {
		ctx = context.Background()
	}
	evidence := &workflowRunCreateEvidence{maxChanges: execution.MaxChanges, preview: execution.Mode == workflowRunModePreview}
	return context.WithValue(ctx, workflowRunEvidenceKey{}, evidence), evidence
}

// recordWorkflowRunMutation reports an engine result to the workflow step
// collector carried by ctx, if any. runMutation calls it for every run.
func recordWorkflowRunMutation(ctx context.Context, env *mutation.Envelope) {
	evidence := workflowRunStepFrom(ctx)
	if evidence == nil || env == nil {
		return
	}
	evidence.mu.Lock()
	for _, op := range env.Plan.Operations {
		if len(op.Changes) > 0 {
			evidence.ops = append(evidence.ops, op)
		}
	}
	if env.Plan.Summary.Destructive > 0 {
		evidence.plan = append(evidence.plan, env.Plan.Operations...)
	}
	if env.Result != nil {
		// The engine emits one result per planned op in plan order, including
		// skipped and not-attempted ops.
		for i, item := range env.Result.Items {
			if !workflowRunOpCreates(env.Plan.Operations[i].Kind) {
				continue
			}
			detail, _ := item.Reason.(map[string]any)
			switch {
			case item.Status != "applied" && detail["committed"] != true:
			case item.Status == "failed" && env.Plan.Operations[i].Kind == "attachment_upload":
				// The item exists but its file is not registered. A retry finds
				// that item and finishes the upload.
			case item.Status != "applied" && detail["outcome"] == "unknown":
				// A connector save has no write token, and Zotero forgets a
				// Web API token after hours, so a replay can duplicate it.
				if evidence.unknown == nil {
					evidence.unknown = make(map[string]int)
				}
				evidence.unknown[env.Operation]++
			default:
				if evidence.applied == nil {
					evidence.applied = make(map[string]int)
				}
				evidence.applied[env.Operation]++
			}
		}
	}
	evidence.mu.Unlock()
}

func workflowRunOpCreates(kind string) bool {
	switch kind {
	case importPDFCreateKind, "import_pdf_duplicate_attach", "import_attach", "attachment_link", "attachment_upload":
		return true
	default:
		return strings.HasSuffix(kind, "_create")
	}
}

func (e *workflowRunCreateEvidence) destructivePlan() []mutation.Op {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.plan
}

// committedCreateOutcomes names the creates a failed step committed, and those
// whose outcome is unknown. A non-empty result blocks automatic resume.
func (e *workflowRunCreateEvidence) committedCreateOutcomes() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var parts []string
	for _, group := range []struct {
		counts map[string]int
		suffix string
	}{{e.applied, ""}, {e.unknown, " with an unknown outcome"}} {
		operations := make([]string, 0, len(group.counts))
		for operation := range group.counts {
			operations = append(operations, operation)
		}
		sort.Strings(operations)
		for _, operation := range operations {
			parts = append(parts, fmt.Sprintf("%d %s create(s)%s", group.counts[operation], operation, group.suffix))
		}
	}
	return strings.Join(parts, ", ")
}

// dropStaleWorkflowRunSkips makes a resume decide a "when" skip again if the
// step it depended on runs again. The skip answered that step's old outcome;
// keeping it would report ok for a step whose condition now holds. Specs only
// name earlier steps in "when", so one pass in order covers chains.
func dropStaleWorkflowRunSkips(spec workflowRunSpec, completed map[int]workflowRunCheckpointStep) {
	indexByName := make(map[string]int, len(spec.Steps))
	for i, step := range spec.Steps {
		index := i + 1
		if step.When != nil && completed[index].Status == "skipped" {
			if _, done := completed[indexByName[step.When.Step]]; !done {
				delete(completed, index)
			}
		}
		if step.Name != "" {
			indexByName[step.Name] = index
		}
	}
}

func checkpointWorkflowRunStep(execution workflowRunExecution, index int, name, status, output string, target *workflowRunStepTarget) error {
	if execution.Checkpoint == nil {
		return nil
	}
	checkpointStep := workflowRunCheckpointStep{
		Index:  index,
		Name:   name,
		Status: status,
		Output: output,
	}
	if target != nil {
		recorded := *target
		checkpointStep.Target = &recorded
		// A run that started without knowing its library binds the
		// checkpoint as soon as a step on the run's own target learns it.
		if execution.Checkpoint.Library == "" && target.Library != "" && target.Config == execution.Config &&
			target.Group == canonicalGroupID(execution.Checkpoint.Group) {
			execution.Checkpoint.Library = target.Library
		}
	}
	for i, completed := range execution.Checkpoint.Completed {
		if completed.Index != index {
			continue
		}
		execution.Checkpoint.Completed[i] = checkpointStep
		if err := writeWorkflowRunCheckpoint(execution.CheckpointPath, *execution.Checkpoint); err != nil {
			execution.Checkpoint.Completed[i] = completed
			return fmt.Errorf("checkpoint workflow step %d: %w", index, err)
		}
		return nil
	}

	execution.Checkpoint.Completed = append(execution.Checkpoint.Completed, checkpointStep)
	if err := writeWorkflowRunCheckpoint(execution.CheckpointPath, *execution.Checkpoint); err != nil {
		execution.Checkpoint.Completed = execution.Checkpoint.Completed[:len(execution.Checkpoint.Completed)-1]
		return fmt.Errorf("checkpoint workflow step %d: %w", index, err)
	}
	return nil
}

func workflowRunRememberStepResult(results map[string]workflowRunStepResult, name, status, output string) {
	if name == "" {
		return
	}
	results[name] = workflowRunStepResult{
		Status:         status,
		OriginalStatus: status,
		Output:         output,
	}
}

func workflowRunAvailableStepOutput(name string, results map[string]workflowRunStepResult) (string, error) {
	result, exists := results[name]
	if !exists {
		return "", fmt.Errorf("workflow output from step %q is unavailable (status %q)", name, "not_attempted")
	}
	status := result.OriginalStatus
	if status == "" {
		status = result.Status
	}
	if status != "ok" {
		return "", fmt.Errorf("workflow output from step %q is unavailable (status %q)", name, status)
	}
	return result.Output, nil
}

func substituteWorkflowRunStepArgs(args []string, vars map[string]string, results map[string]workflowRunStepResult, triggerDocument any) ([]string, error) {
	substituted := make([]string, len(args))
	for i, arg := range args {
		value, err := substituteWorkflowRunStepArg(arg, vars, results, triggerDocument)
		if err != nil {
			return nil, err
		}
		substituted[i] = value
	}
	return substituted, nil
}

func substituteWorkflowRunStepArg(arg string, vars map[string]string, results map[string]workflowRunStepResult, triggerDocument any) (string, error) {
	var substituted strings.Builder
	substituted.Grow(len(arg))
	for offset := 0; offset < len(arg); {
		start := strings.Index(arg[offset:], "${")
		if start == -1 {
			substituted.WriteString(arg[offset:])
			break
		}
		start += offset
		substituted.WriteString(arg[offset:start])
		end := strings.IndexByte(arg[start+2:], '}')
		if end == -1 {
			return "", fmt.Errorf("invalid workflow placeholder %q", arg[start:])
		}
		end += start + 2
		text := arg[start : end+1]
		placeholder, ok := workflowRunParsePlaceholder(text)
		if !ok {
			return "", fmt.Errorf("invalid workflow placeholder %q", text)
		}
		value, err := resolveWorkflowRunPlaceholder(placeholder, vars, results, triggerDocument)
		if err != nil {
			return "", err
		}
		substituted.WriteString(value)
		offset = end + 1
	}
	return substituted.String(), nil
}

// errWorkflowRunNoTrigger refuses a trigger read in a run without a batch.
var errWorkflowRunNoTrigger = errors.New("workflow trigger values are unavailable: this run has no trigger batch")

func resolveWorkflowRunPlaceholder(placeholder workflowRunPlaceholder, vars map[string]string, results map[string]workflowRunStepResult, triggerDocument any) (string, error) {
	switch placeholder.kind {
	case "vars":
		value, exists := vars[placeholder.name]
		if !exists {
			return "", fmt.Errorf("workflow variable %q is unavailable", placeholder.name)
		}
		return value, nil
	case "steps":
		output, err := workflowRunAvailableStepOutput(placeholder.name, results)
		if err != nil {
			return "", err
		}
		if placeholder.selector == "" {
			return strings.TrimSpace(output), nil
		}
		document, err := decodeWorkflowRunJSON(output)
		var value string
		if err == nil {
			value, err = workflowRunSelectArgument(document, placeholder.selector)
		}
		if err != nil {
			return "", fmt.Errorf("select %q from step %q output: %w", placeholder.selector, placeholder.name, err)
		}
		return value, nil
	case "trigger":
		if triggerDocument == nil {
			return "", errWorkflowRunNoTrigger
		}
		value, err := workflowRunSelectArgument(triggerDocument, placeholder.selector)
		if err != nil {
			return "", fmt.Errorf("select %q from the trigger batch: %w", placeholder.selector, err)
		}
		return value, nil
	}
	return "", fmt.Errorf("invalid workflow placeholder kind %q", placeholder.kind)
}

// workflowRunStepStdin resolves a step's stdin: the raw stdin_from output,
// its stdin_select values, or stdin_trigger values, one value per line. A
// selection with no values returns a skip reason instead of stdin.
func workflowRunStepStdin(step workflowRunStepSpec, results map[string]workflowRunStepResult, triggerDocument any) (*string, string, error) {
	if step.StdinTrigger != "" {
		if triggerDocument == nil {
			return nil, "", errWorkflowRunNoTrigger
		}
		lines, count, err := workflowRunSelectLines(triggerDocument, step.StdinTrigger)
		if err != nil {
			return nil, "", fmt.Errorf("stdin_trigger: select %q from the trigger batch: %w", step.StdinTrigger, err)
		}
		if count == 0 {
			return nil, "stdin_trigger selected no values", nil
		}
		return &lines, "", nil
	}
	if step.StdinFrom == "" {
		return nil, "", nil
	}
	output, err := workflowRunAvailableStepOutput(step.StdinFrom, results)
	if err != nil {
		return nil, "", err
	}
	if step.StdinSelect == "" {
		return &output, "", nil
	}
	document, err := decodeWorkflowRunJSON(output)
	var lines string
	var count int
	if err == nil {
		lines, count, err = workflowRunSelectLines(document, step.StdinSelect)
	}
	if err != nil {
		return nil, "", fmt.Errorf("stdin_select: select %q from step %q output: %w", step.StdinSelect, step.StdinFrom, err)
	}
	if count == 0 {
		return nil, "stdin_select selected no values", nil
	}
	return &lines, "", nil
}

// workflowRunTriggerEvent is one change event: the type ("upsert",
// "trash" or "delete"), the resource, and the key that tail emitted for it.
type workflowRunTriggerEvent struct {
	Event    string `json:"event"`
	Resource string `json:"resource"`
	Key      string `json:"key"`
}

// workflowRunTrigger is the read-only change batch that started a run. Steps
// read it through ${trigger.json:PATH} and stdin_trigger. It is checkpointed
// so --resume replays the same batch.
type workflowRunTrigger struct {
	Source   string                    `json:"source"`
	Resource string                    `json:"resource"`
	Events   []workflowRunTriggerEvent `json:"events"`
	// UpsertKeys lists each upserted key once, in event order. A key that is
	// also deleted in the batch is only in DeleteKeys. TrashKeys does the same
	// for items in the trash.
	UpsertKeys []string `json:"upsert_keys"`
	TrashKeys  []string `json:"trash_keys"`
	DeleteKeys []string `json:"delete_keys"`
}

// newWorkflowRunTrigger builds a bounded trigger batch. It refuses a batch
// above workflowRunTriggerMaxEvents rather than truncate it, because a
// partial key list would silently leave changed records out.
func newWorkflowRunTrigger(source, resource string, events []workflowRunTriggerEvent) (*workflowRunTrigger, error) {
	if len(events) > workflowRunTriggerMaxEvents {
		return nil, fmt.Errorf("the batch has %d change events, above the %d-event limit for workflows that read trigger values", len(events), workflowRunTriggerMaxEvents)
	}
	trigger := &workflowRunTrigger{
		Source:     source,
		Resource:   resource,
		Events:     append(make([]workflowRunTriggerEvent, 0, len(events)), events...),
		UpsertKeys: []string{},
		TrashKeys:  []string{},
		DeleteKeys: []string{},
	}
	deleted := make(map[string]struct{})
	for _, event := range events {
		if event.Event != "delete" {
			continue
		}
		if _, seen := deleted[event.Key]; !seen {
			deleted[event.Key] = struct{}{}
			trigger.DeleteKeys = append(trigger.DeleteKeys, event.Key)
		}
	}
	listed := make(map[string]struct{})
	for _, event := range events {
		if event.Event != "upsert" && event.Event != "trash" {
			continue
		}
		if _, gone := deleted[event.Key]; gone {
			continue
		}
		// One window holds an object once, and tailChangeBatch.merge keeps the
		// latest event per key, so no key is both upserted and trashed.
		if _, seen := listed[event.Key]; seen {
			continue
		}
		listed[event.Key] = struct{}{}
		if event.Event == "trash" {
			trigger.TrashKeys = append(trigger.TrashKeys, event.Key)
		} else {
			trigger.UpsertKeys = append(trigger.UpsertKeys, event.Key)
		}
	}
	return trigger, nil
}

// workflowRunTriggerDocument returns the batch as the generic JSON value the
// selectors read, or nil for a run without a batch.
func workflowRunTriggerDocument(trigger *workflowRunTrigger) (any, error) {
	if trigger == nil {
		return nil, nil
	}
	data, err := json.Marshal(trigger)
	if err != nil {
		return nil, fmt.Errorf("encode workflow trigger batch: %w", err)
	}
	return decodeWorkflowRunJSON(string(data))
}

// decodeWorkflowRunJSON parses step output that must be exactly one JSON
// value. Numbers stay json.Number so a selected key or ID keeps its text.
func decodeWorkflowRunJSON(text string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the output is empty, not JSON")
		}
		return nil, fmt.Errorf("the output is not valid JSON: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("the output has more content after its JSON value")
	}
	return document, nil
}

const (
	workflowRunSelectField = iota
	workflowRunSelectIndex
	workflowRunSelectEach
	workflowRunSelectFilter
)

type workflowRunSelectorStep struct {
	kind  int
	token string // source text, for errors
	name  string // object field, or the field a filter compares
	value string // filter value
	index int
}

// workflowRunSelector is a parsed JSON selector. The grammar is bounded:
//
//	PATH    = SEGMENT *("." SEGMENT)
//	SEGMENT = FIELD *("[" (INDEX | "" | FIELD "=" VALUE) "]")
//	FIELD   = 1*(ALPHA | DIGIT | "_" | "-")
//
// Only the first segment may omit FIELD, to index a top-level array. [N]
// takes element N, [] takes every element, and [field=value] keeps the
// object elements whose field is a string, number, or boolean equal to
// value. [] and [field=value] can select several values (fanOut).
type workflowRunSelector struct {
	steps  []workflowRunSelectorStep
	fanOut bool
}

func parseWorkflowRunSelector(text string) (workflowRunSelector, error) {
	var selector workflowRunSelector
	if text == "" {
		return selector, errors.New("JSON selector is empty")
	}
	if len(text) > workflowRunSelectorMaxLength {
		return selector, fmt.Errorf("JSON selector %q is longer than %d characters", text, workflowRunSelectorMaxLength)
	}
	for i := 0; i < len(text); {
		start := i
		for i < len(text) && workflowRunSelectorNameByte(text[i]) {
			i++
		}
		if i > start {
			selector.steps = append(selector.steps, workflowRunSelectorStep{kind: workflowRunSelectField, token: text[start:i], name: text[start:i]})
		} else if start != 0 || text[i] != '[' {
			return selector, fmt.Errorf("JSON selector %q needs a field name at offset %d", text, start)
		}
		for i < len(text) && text[i] == '[' {
			end := strings.IndexByte(text[i:], ']')
			if end == -1 {
				return selector, fmt.Errorf("JSON selector %q has an unclosed [", text)
			}
			step, err := parseWorkflowRunSelectorBracket(text[i : i+end+1])
			if err != nil {
				return selector, fmt.Errorf("JSON selector %q: %w", text, err)
			}
			if step.kind == workflowRunSelectEach || step.kind == workflowRunSelectFilter {
				selector.fanOut = true
			}
			selector.steps = append(selector.steps, step)
			i += end + 1
		}
		if i == len(text) {
			break
		}
		if text[i] != '.' {
			return selector, fmt.Errorf("JSON selector %q has an unexpected %q at offset %d", text, text[i], i)
		}
		i++
		if i == len(text) {
			return selector, fmt.Errorf("JSON selector %q ends with a dot", text)
		}
	}
	if len(selector.steps) > workflowRunSelectorMaxSteps {
		return selector, fmt.Errorf("JSON selector %q has more than %d steps", text, workflowRunSelectorMaxSteps)
	}
	return selector, nil
}

// parseWorkflowRunArgumentSelector parses a selector for one argument value,
// which must select exactly one value.
func parseWorkflowRunArgumentSelector(text string) (workflowRunSelector, error) {
	selector, err := parseWorkflowRunSelector(text)
	if err != nil {
		return selector, err
	}
	if selector.fanOut {
		return selector, fmt.Errorf("JSON selector %q can select several values, but an argument takes one; use [N], or pipe a list with stdin_select or stdin_trigger", text)
	}
	return selector, nil
}

func parseWorkflowRunSelectorBracket(token string) (workflowRunSelectorStep, error) {
	step := workflowRunSelectorStep{token: token}
	inner := token[1 : len(token)-1]
	if inner == "" {
		step.kind = workflowRunSelectEach
		return step, nil
	}
	if name, value, ok := strings.Cut(inner, "="); ok {
		if !workflowRunSelectorName(name) || value == "" || strings.ContainsAny(value, "[{}") {
			return step, fmt.Errorf("%s must be [field=value] with a field name and a non-empty value", token)
		}
		step.kind = workflowRunSelectFilter
		step.name = name
		step.value = value
		return step, nil
	}
	if len(inner) > 6 || !workflowRunSelectorDigits(inner) {
		return step, fmt.Errorf("%s must be [], [N] with N below 1000000, or [field=value]", token)
	}
	index, err := strconv.Atoi(inner)
	if err != nil {
		return step, fmt.Errorf("%s: %w", token, err)
	}
	step.kind = workflowRunSelectIndex
	step.index = index
	return step, nil
}

func workflowRunSelectorNameByte(c byte) bool {
	return c == '_' || c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func workflowRunSelectorName(text string) bool {
	if text == "" {
		return false
	}
	for i := range len(text) {
		if !workflowRunSelectorNameByte(text[i]) {
			return false
		}
	}
	return true
}

func workflowRunSelectorDigits(text string) bool {
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return text != ""
}

// selectFrom applies the selector to a decoded JSON value. A missing field,
// an out-of-range index, or a value of the wrong JSON type fails closed; only
// a filter that matches no element yields an empty result.
func (s workflowRunSelector) selectFrom(document any) ([]any, error) {
	current := []any{document}
	for _, step := range s.steps {
		next := make([]any, 0, len(current))
		for _, value := range current {
			if step.kind == workflowRunSelectField {
				object, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("field %q needs an object, found %s", step.name, workflowRunJSONKind(value))
				}
				member, ok := object[step.name]
				if !ok {
					return nil, fmt.Errorf("field %q is missing", step.name)
				}
				next = append(next, member)
				continue
			}
			array, ok := value.([]any)
			if !ok {
				return nil, fmt.Errorf("%s needs an array, found %s", step.token, workflowRunJSONKind(value))
			}
			switch step.kind {
			case workflowRunSelectIndex:
				if step.index >= len(array) {
					return nil, fmt.Errorf("%s is out of range: the array has %d element(s)", step.token, len(array))
				}
				next = append(next, array[step.index])
			case workflowRunSelectEach:
				next = append(next, array...)
			case workflowRunSelectFilter:
				for _, element := range array {
					object, ok := element.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("%s needs an array of objects, found an element that is %s", step.token, workflowRunJSONKind(element))
					}
					if text, ok := workflowRunSelectorScalarText(object[step.name]); ok && text == step.value {
						next = append(next, element)
					}
				}
			}
		}
		current = next
	}
	return current, nil
}

// workflowRunSelectArgument selects the one string, number, or boolean an
// argument value takes. Command and flag identity are checked after
// substitution (validateWorkflowRunResolvedStepArgs), so a selected value
// can fill a value but never choose a command or a flag.
func workflowRunSelectArgument(document any, selectorText string) (string, error) {
	selector, err := parseWorkflowRunArgumentSelector(selectorText)
	if err != nil {
		return "", err
	}
	values, err := selector.selectFrom(document)
	if err != nil {
		return "", err
	}
	text, ok := workflowRunSelectorScalarText(values[0])
	if !ok {
		return "", fmt.Errorf("selected %s, but an argument takes a string, number, or boolean", workflowRunJSONKind(values[0]))
	}
	return text, nil
}

// workflowRunSelectLines renders the selected values one per line for stdin.
// A selected array contributes its elements. Every line value must be a
// string, number, or boolean without a line break.
func workflowRunSelectLines(document any, selectorText string) (string, int, error) {
	selector, err := parseWorkflowRunSelector(selectorText)
	if err != nil {
		return "", 0, err
	}
	values, err := selector.selectFrom(document)
	if err != nil {
		return "", 0, err
	}
	var lines strings.Builder
	count := 0
	addLine := func(value any) error {
		text, ok := workflowRunSelectorScalarText(value)
		if !ok {
			return fmt.Errorf("selected %s, but stdin takes strings, numbers, or booleans, one per line", workflowRunJSONKind(value))
		}
		if strings.ContainsAny(text, "\r\n") {
			return errors.New("selected a value with a line break, but stdin takes one value per line")
		}
		lines.WriteString(text)
		lines.WriteByte('\n')
		count++
		return nil
	}
	for _, value := range values {
		if elements, ok := value.([]any); ok {
			for _, element := range elements {
				if err := addLine(element); err != nil {
					return "", 0, err
				}
			}
			continue
		}
		if err := addLine(value); err != nil {
			return "", 0, err
		}
	}
	return lines.String(), count, nil
}

func workflowRunSelectorScalarText(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case json.Number:
		return typed.String(), true
	case bool:
		return strconv.FormatBool(typed), true
	}
	return "", false
}

func workflowRunJSONKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "a boolean"
	}
	return fmt.Sprintf("%T", value)
}

func validateWorkflowRunResolvedStepArgs(root *cobra.Command, stepIndex int, literalArgs, resolvedArgs []string) error {
	for i, arg := range resolvedArgs {
		literal := literalArgs[i]
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(literal, "-") {
			return fmt.Errorf("workflow step %d resolves %q as a flag; substitutions are data, not flags", stepIndex, arg)
		}
		// A substitution may fill a flag's value but never build or rename the
		// flag itself: --tag=${vars.T} is allowed, --${vars.F} is not.
		if strings.HasPrefix(literal, "-") {
			litName, resName := workflowRunFlagName(literal), workflowRunFlagName(arg)
			if strings.Contains(litName, "${") || litName != resName {
				return fmt.Errorf("workflow step %d resolves flag %q from a substitution; only flag values may be substituted", stepIndex, arg)
			}
		}
	}
	if workflowRunStepInvokesWorkflow(resolvedArgs) {
		return fmt.Errorf("workflow step %d invokes %q; workflow run cannot invoke workflow commands", stepIndex, "workflow")
	}
	// Substitution must not change which command a step runs: a ${...} in a
	// command-selecting positional could otherwise redirect to a different or
	// MCP-hidden subcommand (e.g. capabilities -> capabilities drift). Compare
	// only the resolved command identity — an unknown command resolves the same
	// way for both and falls through to execution's own "unknown command" error.
	litCmd, _, _ := root.Find(workflowRunStepPositionalsWithRoot(root, literalArgs))
	resCmd, _, _ := root.Find(workflowRunStepPositionalsWithRoot(root, resolvedArgs))
	if litCmd != resCmd {
		return fmt.Errorf("workflow step %d resolves to a different command after substitution; command-selecting arguments cannot be substituted", stepIndex)
	}
	return nil
}

func workflowRunFlagName(tok string) string {
	if i := strings.IndexByte(tok, '='); i >= 0 {
		return tok[:i]
	}
	return tok
}

func workflowRunStepAppendRuntimeFlags(args []string, agent, noInput bool) []string {
	flags := make([]string, 0, 2)
	if agent {
		flags = append(flags, "--agent")
	}
	if noInput {
		flags = append(flags, "--no-input")
	}
	return workflowRunStepInsertFlags(args, flags...)
}

func workflowRunStepExecutionError(err error, stderr string) string {
	diagnostic := strings.TrimSpace(stderr)
	if diagnostic == "" {
		return err.Error()
	}
	return fmt.Sprintf("%v: %s", err, diagnostic)
}

// workflowRunStepCommandErr refuses a step that names no runnable command. An
// explicit --help still prints help.
func workflowRunStepCommandErr(root *cobra.Command, args []string) error {
	if err := unknownSubcommandErr(root, args); err != nil {
		return err
	}
	command, rest, err := root.Find(args)
	if err != nil || command.Runnable() {
		return nil // Cobra reports resolution errors itself.
	}
	for _, flag := range []string{"--help", "-h", "--version"} {
		if slices.Contains(rest, flag) {
			return nil
		}
	}
	return usageErr(fmt.Errorf("%q is a command group, so the step runs nothing; name one of its subcommands", command.CommandPath()))
}

// workflowStepKey marks the context of a command that a workflow runs as a step.
type workflowStepKey struct{}

func inWorkflowStep(ctx context.Context) bool {
	return ctx != nil && ctx.Value(workflowStepKey{}) != nil
}

func executeWorkflowRunStepWithRoot(ctx context.Context, root *cobra.Command, args []string, stdin *string) (string, string, error) {
	root.SetArgs(args)
	switch {
	case stdin != nil:
		root.SetIn(strings.NewReader(*stdin))
	case mcpSurfaceActive():
		// A step without stdin_from would fall back to os.Stdin, which under a
		// stdio MCP server is the JSON-RPC transport. This root is built here,
		// not by the MCP executor that bound the outer command's input, so it
		// needs the same empty reader.
		root.SetIn(strings.NewReader(""))
	}
	var stdout ceilingBuffer
	var stderr ceilingBuffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)

	restore := snapshotCLIGlobals()
	defer restore()
	// Cobra answers a mistyped subcommand and a bare command group with help
	// text and success, so the step would report ok having run nothing.
	if err := workflowRunStepCommandErr(root, args); err != nil {
		return "", "", err
	}
	// ExecuteRootInProcess, not ExecuteContext: a step's args are Cobra args and
	// may carry the global --deliver, whose spool this process would otherwise
	// keep open and never unlink.
	err := ExecuteRootInProcess(context.WithValue(ctx, workflowStepKey{}, true), root)

	// A command that ignores its write errors would otherwise finish with
	// silently truncated output, and truncated output here is not cosmetic:
	// it feeds ${steps.<name>.output}, StdinFrom, and the resume checkpoint.
	// Failing the step is the only honest outcome. Do not materialize the
	// retained prefix: it has already exceeded the workflow's contract and a
	// failed step's output is unavailable to downstream dataflow.
	if stdout.overflowed || stderr.overflowed {
		return "", "", errWorkflowStepOutputTooLarge()
	}
	return stdout.String(), stderr.String(), err
}

// workflowRunStepOutputCeiling is a tripwire, not a budget. Step output is a
// contract -- substitution, piping, and resume all read the full text, so it
// cannot be capped the way a display value can (workflowRunOutputLimit trims
// only what the report renders). What it can do is refuse to grow without
// bound: past this point the run was heading for an OOM, and a named error
// beats being killed by the allocator. A var so tests can trip it without
// allocating a quarter gigabyte.
var workflowRunStepOutputCeiling = 256 << 20

func errWorkflowStepOutputTooLarge() error {
	return fmt.Errorf(
		"workflow step produced more than %d MiB of output; step output is piped and checkpointed in full, so narrow the step (--limit, --select, --compact) or write to a file instead",
		workflowRunStepOutputCeiling>>20)
}

type ceilingBuffer struct {
	buf        bytes.Buffer
	overflowed bool
}

func (b *ceilingBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > workflowRunStepOutputCeiling {
		b.overflowed = true
		return 0, errWorkflowStepOutputTooLarge()
	}
	return b.buf.Write(p)
}

func (b *ceilingBuffer) String() string { return b.buf.String() }

func capWorkflowRunOutput(output string) string {
	if len(output) <= workflowRunOutputLimit {
		return output
	}
	marker := "\n[workflow output truncated]\n"
	keep := workflowRunOutputLimit - len(marker)
	if keep < 0 {
		keep = workflowRunOutputLimit
		marker = ""
	}
	return output[:keep] + marker
}

func renderWorkflowRunReport(cmd *cobra.Command, flags *rootFlags, report workflowRunReport) error {
	if flags.asJSON || flags.compact || flags.selectFields != "" || flags.csv {
		return printChangeResult(cmd.OutOrStdout(), report, flags)
	}

	out := cmd.OutOrStdout()
	if report.RunID == "" {
		fmt.Fprintf(out, "mode\t%s\n", report.Mode)
	} else {
		fmt.Fprintf(out, "mode\t%s\trun_id\t%s\n", report.Mode, report.RunID)
	}
	for _, step := range report.Steps {
		label := step.Name
		if label == "" {
			label = strings.Join(step.Args, " ")
		}
		if label == "" {
			label = "(root)"
		}
		// Arguments, reasons and errors can carry library or remote text.
		label = sanitizeForTerminal(label)
		if step.Error != "" {
			fmt.Fprintf(out, "%d\t%s\t%s: %s\n", step.Index, label, step.Status, sanitizeErrorForTerminal(step.Error))
			if step.Reason != "" {
				fmt.Fprintf(out, "  %s\n", sanitizeForTerminal(step.Reason))
			}
		} else if step.Reason != "" {
			fmt.Fprintf(out, "%d\t%s\t%s (%s)\n", step.Index, label, step.Status, sanitizeForTerminal(step.Reason))
		} else {
			fmt.Fprintf(out, "%d\t%s\t%s\n", step.Index, label, step.Status)
		}
		if report.Mode == workflowRunModePreview && step.Destructive {
			fmt.Fprintln(out, "  destructive: requires --allow-destructive on workflow run")
			if len(step.Plan) > 0 {
				plan, err := json.MarshalIndent(step.Plan, "  ", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "  plan: %s\n", sanitizeErrorForTerminal(string(plan)))
			} else if step.Output != "" {
				fmt.Fprintln(out, sanitizeErrorForTerminal(step.Output))
			}
		}
	}
	printWorkflowRunWarnings(cmd, report)
	return nil
}

// printWorkflowRunWarnings keeps warnings on stderr, apart from the report.
func printWorkflowRunWarnings(cmd *cobra.Command, report workflowRunReport) {
	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", sanitizeForTerminal(warning))
	}
}

func workflowRunFailureCount(report workflowRunReport) int {
	failures := 0
	for _, step := range report.Steps {
		if step.Status == "failed" {
			failures++
		}
	}
	return failures
}
