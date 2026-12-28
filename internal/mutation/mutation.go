// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package mutation is the shared write-safety engine: a plan/apply state machine
// with a stable JSON envelope and gates (max-changes, destructive opt-in). It is
// transport- and flag-agnostic — callers translate their flags into Options and
// provide each operation's apply closure. Rendering and flag binding live in the
// cli adapter (internal/cli/mutate.go) so this package has no cobra/cli dependency.
//
// The shared mutation envelope is used by item enrichment, moves, tags,
// duplicate handling, reading lists, materialized searches, and tag audits.
package mutation

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// SchemaVersion is the version stamped into every Envelope.
const SchemaVersion = 1

// Change is a single field-level edit within an operation.
type Change struct {
	Field   string `json:"field"`
	Add     any    `json:"add,omitempty"`
	Remove  any    `json:"remove,omitempty"`
	TagType int    `json:"tag_type,omitempty"`
}

// Op is one planned mutation against one item. Apply performs the write and is
// never serialized; the engine calls it only in apply mode after gates pass.
type Op struct {
	ID              string                                        `json:"id"`
	Key             string                                        `json:"key"`
	Kind            string                                        `json:"kind"`
	ExpectedVersion int                                           `json:"expected_version"`
	Changes         []Change                                      `json:"changes"`
	Destructive     bool                                          `json:"destructive,omitempty"`
	Apply           func() (status string, reason any, err error) `json:"-"`
	// InvalidReason, when non-empty, marks the op's local input as invalid
	// (missing file, malformed URL). Plan builders set it so a preview refuses
	// with the same result as apply: Run counts the op in plan.summary.invalid,
	// returns ok:false with error code "invalid_input", and never applies.
	InvalidReason string `json:"invalid_reason,omitempty"`
	// Detail, when set, describes where the op's values came from (for
	// example the provider and date of an enrichment). It is recorded in the
	// journal as JournalOp.Detail; an op without it serialises as before.
	Detail     map[string]any `json:"detail,omitempty"`
	NoOpReason any            `json:"-"`
	// Dispatched, when set, reports whether this op's write already left the
	// process inside an earlier op's Apply (a shared save session or batch
	// request). After the run stops, for cancellation or a failure limit, such
	// an op still reports its real outcome through Apply: not_attempted would
	// hide a committed write and invite a duplicating retry. Ops without it
	// keep the plain not_attempted verdict.
	Dispatched func() bool `json:"-"`
	// Revert, when set, returns the changes that undo this op's write, as
	// captured from live state while Apply ran: the value a field held before
	// the write, the exact line appended to Extra. BuildJournalEntry calls it
	// only for an applied op and records the result as JournalOp.Revert, and
	// InverseOps replays that record instead of inverting Changes. An op whose
	// Changes already invert losslessly (tag and collection membership) leaves
	// it nil.
	Revert func() []Change `json:"-"`
	// Effective, when set, returns the part of Changes that actually took
	// effect while Apply ran. An inverse op skips whatever the live item no
	// longer holds (a field the user has since corrected, a tag already gone),
	// so the plan can name writes the request never carried. The mirror
	// write-through replays and records these for an applied op; nil means the
	// whole of Changes landed.
	Effective func() []Change `json:"-"`
	// Reconciles marks an op whose write was computed against the live
	// write-plane item rather than layered onto earlier unconfirmed writes (a
	// journal undo). The mirror write-through records its changes as the item's
	// whole pending-write marker instead of accumulating them, so an earlier
	// entry the op did not send is not replayed over the live state.
	Reconciles bool `json:"-"`
	// Undoes links an undo checkpoint to the original run.
	Undoes string `json:"-"`
}

// PlanSummary counts the planned operations before apply.
type PlanSummary struct {
	Selected    int `json:"selected"`
	Planned     int `json:"planned"`
	NoOp        int `json:"no_op"`
	Invalid     int `json:"invalid"`
	Destructive int `json:"destructive"`
}

// ResultItem is the outcome of one applied operation. Item carries the post-write
// state of the affected item when the cli adapter can compute it (read-your-writes),
// so callers — especially MCP agents — need no follow-up read.
type ResultItem struct {
	OpID   string         `json:"op_id"`
	Key    string         `json:"key"`
	Status string         `json:"status"`
	Reason any            `json:"reason,omitempty"`
	Item   map[string]any `json:"item,omitempty"`
}

// ResultSummary aggregates apply outcomes.
type ResultSummary struct {
	Attempted    int `json:"attempted"`
	Applied      int `json:"applied"`
	NoOp         int `json:"no_op"`
	Skipped      int `json:"skipped"`
	Conflicts    int `json:"conflicts"`
	Failed       int `json:"failed"`
	NotAttempted int `json:"not_attempted"`
}

// Error is a structured gate or engine error surfaced in the envelope.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error returns the gate code and actionable message for error-only callers.
func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Plan is the previewed set of operations.
type Plan struct {
	Summary    PlanSummary `json:"summary"`
	Operations []Op        `json:"operations"`
}

// Result is the applied outcome.
type Result struct {
	Summary ResultSummary `json:"summary"`
	Items   []ResultItem  `json:"items"`
}

// Envelope is the stable preview/apply contract returned to callers. The
// outcome and the journal run ID render before the plan: a transport that cuts
// a large result (MCP) keeps its start.
type Envelope struct {
	SchemaVersion int      `json:"schema_version"`
	OK            bool     `json:"ok"`
	Operation     string   `json:"operation"`
	Mode          string   `json:"mode"`
	PreviewReason string   `json:"preview_reason,omitempty"`
	Error         *Error   `json:"error,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
	Journal       any      `json:"journal"`
	Result        *Result  `json:"result"`
	Plan          Plan     `json:"plan"`
	// RunID is the journal run id of an apply (Options.RunID); never rendered.
	RunID  string `json:"-"`
	Undoes string `json:"-"`
	// LocalPlane reports that the writes went to the plane the mirror is read
	// from (--via local), so no read-plane lag has to be bridged.
	LocalPlane bool `json:"-"`
}

// Options carries the resolved write-safety knobs, decoupled from any flag type.
type Options struct {
	Yes              bool
	DryRun           bool
	Agent            bool
	MaxChanges       int
	AllowDestructive bool
	ContinueOnError  bool
	MaxFailures      int
	// Context aborts a multi-operation run between operations. An in-flight
	// Apply is cancelled by the context its own transport already carries; this
	// stops the engine from starting the next one. A nil Context never cancels.
	Context context.Context
	// RunID, when set, is the journal run id Run stamps on the Envelope so the
	// final journal entry reuses the id the per-op records already carry.
	RunID string
}

// Mode is the resolved preview/apply decision.
type Mode struct {
	Apply         bool
	Mode          string
	PreviewReason string
}

// ResolveMode decides whether the run previews or applies.
func ResolveMode(o Options) Mode {
	if o.Yes && !o.DryRun {
		return Mode{Apply: true, Mode: "apply"}
	}
	reason := "default"
	if o.DryRun {
		reason = "dry_run"
	}
	return Mode{Mode: "preview", PreviewReason: reason}
}

// EffectiveMaxChanges resolves the cap: an explicit non-negative limit wins,
// else 50 under --agent, else 500.
func EffectiveMaxChanges(o Options) int {
	if o.MaxChanges >= 0 {
		return o.MaxChanges
	}
	if o.Agent {
		return 50
	}
	return 500
}

// CheckGates enforces the max-changes cap and destructive opt-in.
func CheckGates(o Options, ops []Op) *Error {
	planned := 0
	destructive := false
	for _, op := range ops {
		if len(op.Changes) > 0 {
			planned++
		}
		if op.Destructive {
			destructive = true
		}
	}
	cap := EffectiveMaxChanges(o)
	if planned > cap {
		return &Error{
			Code:    "max_changes_exceeded",
			Message: fmt.Sprintf("planned %d change(s), which exceeds the cap of %d; raise the limit with --max-changes", planned, cap),
		}
	}
	if destructive && !o.AllowDestructive {
		return &Error{
			Code:    "destructive_opt_in_required",
			Message: "destructive changes require --allow-destructive",
		}
	}
	return nil
}

// Run builds the preview envelope and, in apply mode, executes each operation's
// Apply closure with fail-fast / continue-on-error semantics.
func Run(o Options, operation string, ops []Op) (Envelope, error) {
	return RunObserved(o, operation, ops, nil)
}

// RunObserved is Run with onOutcome, called after every attempted op, including
// an Apply that returns no_op, and before the next op starts. Planned no-ops
// (empty Changes) and not_attempted ops skip it. It lets a caller record a write
// instead of once after the last op.
//
// A recording failure cannot undo the write that already landed, but it can
// stop the next one: onOutcome returns an error to hold back every later write
// not yet sent, so nothing further is applied that no durable record
// describes. Planned no-ops still run, and writes already dispatched with a
// batch are still collected and observed. When that holds a write back, the
// held ops report not_attempted, the envelope is not ok and carries a warning
// naming what landed, and the run returns that error unwrapped, so the
// caller's own type and exit code survive. When no write was left to hold back
// (it was the last one, or every later one was already dispatched), the error
// stopped nothing: it becomes a warning and the run's outcome stands.
func RunObserved(o Options, operation string, ops []Op, onOutcome func(op Op, item ResultItem) error) (Envelope, error) {
	mode := ResolveMode(o)
	env := Envelope{
		SchemaVersion: SchemaVersion,
		Operation:     operation,
		Mode:          mode.Mode,
		PreviewReason: mode.PreviewReason,
		Plan: Plan{
			Summary:    Summarize(ops),
			Operations: ops,
		},
		Journal: nil,
		RunID:   o.RunID,
	}

	if invalid := firstInvalid(ops); invalid != nil {
		env.OK = false
		env.Error = invalid
		return env, invalid
	}
	if gateErr := CheckGates(o, ops); gateErr != nil {
		env.OK = false
		env.Error = gateErr
		return env, gateErr
	}
	if !mode.Apply {
		env.OK = true
		return env, nil
	}

	result := Result{Items: make([]ResultItem, 0, len(ops))}
	failures := 0
	stop := false
	canceled := false
	collected := 0
	var observeErr error
	observeAt := ""
	heldBack := 0
	for _, op := range ops {
		// Cancellation is checked between operations. The op already running when
		// the context is cancelled is aborted by its own transport; this keeps the
		// engine from starting the next one.
		if !stop && o.Context != nil && o.Context.Err() != nil {
			stop = true
			canceled = true
		}
		// An earlier landed write the observer could not record holds back
		// every write not yet sent, so nothing further lands that no durable
		// record describes. Planned no-ops write nothing and still run.
		holdBack := observeErr != nil && len(op.Changes) > 0
		if stop || holdBack {
			if op.Dispatched == nil || !op.Dispatched() {
				result.Items = append(result.Items, ResultItem{OpID: op.ID, Key: op.Key, Status: "not_attempted"})
				result.Summary.NotAttempted++
				if holdBack {
					heldBack++
				}
				continue
			}
			collected++
		}
		item := ResultItem{OpID: op.ID, Key: op.Key}
		if IsCreateKind(op.Kind) {
			// A create's planned key is often the item type or source
			// identifier, not a Zotero key. Keep the applied result empty until
			// Apply confirms the real key, so the journal cannot target a
			// synthetic placeholder.
			item.Key = ""
		}
		if len(op.Changes) == 0 {
			item.Status = "no_op"
			item.Reason = op.NoOpReason
			result.Summary.Attempted++
			result.Summary.NoOp++
			result.Items = append(result.Items, item)
			continue
		}

		result.Summary.Attempted++
		status, reason, err := apply(op)
		if err != nil && reason == nil {
			reason = err.Error()
		}
		if status == "" {
			if err != nil {
				status = "failed"
			} else {
				status = "applied"
			}
		}
		if err != nil && (status == "applied" || status == "no_op" || status == "skipped") {
			status = "failed"
		}
		item.Status = status
		item.Reason = reason
		// A create cannot know its key until the object exists. When Apply
		// reports the real key in its reason, adopt it — this runs before the
		// journal entry is built, so the journal can target the created object.
		if detail, ok := reason.(map[string]any); ok {
			if applied, ok := detail["key"].(string); ok && applied != "" {
				item.Key = applied
			}
		}
		switch status {
		case "applied":
			result.Summary.Applied++
		case "no_op":
			result.Summary.NoOp++
		case "skipped":
			result.Summary.Skipped++
		case "conflict":
			result.Summary.Conflicts++
			failures++
		case "failed":
			result.Summary.Failed++
			failures++
		default:
			item.Status = "failed"
			if item.Reason == nil {
				item.Reason = fmt.Sprintf("unexpected status %q", status)
			}
			result.Summary.Failed++
			failures++
		}
		result.Items = append(result.Items, item)
		if onOutcome != nil {
			// The hold-back that follows is not negotiable by
			// --continue-on-error: that flag tolerates a failed *write*, not an
			// unrecorded landed one.
			if err := onOutcome(op, item); err != nil && observeErr == nil {
				observeErr, observeAt = err, op.ID
			}
		}

		if (item.Status == "conflict" || item.Status == "failed") && !o.ContinueOnError {
			stop = true
		} else if o.ContinueOnError && o.MaxFailures > 0 && failures >= o.MaxFailures {
			stop = true
		}
	}
	if canceled {
		warning := fmt.Sprintf("run canceled: %v; remaining operations were not attempted", o.Context.Err())
		if collected > 0 {
			warning = fmt.Sprintf("run canceled: %v; %d operation(s) already dispatched report their own outcome, %d were not attempted", o.Context.Err(), collected, result.Summary.NotAttempted)
		}
		env.Warnings = append(env.Warnings, warning)
	}
	if observeErr != nil {
		if heldBack > 0 {
			env.Warnings = append(env.Warnings, fmt.Sprintf("run stopped after operation %s: %v; %d operation(s) landed and are listed in result.items, %d were not attempted", observeAt, observeErr, result.Summary.Applied, result.Summary.NotAttempted))
		} else {
			env.Warnings = append(env.Warnings, fmt.Sprintf("after operation %s: %v; no later write was held back", observeAt, observeErr))
		}
	}
	env.Result = &result
	env.OK = result.Summary.Conflicts == 0 && result.Summary.Failed == 0 && result.Summary.NotAttempted == 0 && env.Plan.Summary.Invalid == 0
	if !env.OK {
		if heldBack > 0 {
			// The observer's own error, unwrapped: it names why the run stopped
			// and carries the exit code its caller chose. It outranks the
			// generic incomplete error even when ops also failed, because an
			// unrecorded landed write is the thing the operator must act on.
			return env, observeErr
		}
		if canceled && o.Context != nil && o.Context.Err() != nil {
			if !anyLanded(result.Items) {
				// Nothing reached the library, so nothing is half-done and
				// there is no journal to reconcile. Saying "incomplete" here
				// invites recovery work for a run that wrote nothing.
				return env, fmt.Errorf("mutation canceled before any write landed: %w", o.Context.Err())
			}
			return env, fmt.Errorf("mutation incomplete: %w", o.Context.Err())
		}
		if o.Context != nil && o.Context.Err() != nil {
			// The last op failed because the run was stopped: name the cause.
			return env, fmt.Errorf("%w: %w", ErrIncomplete, o.Context.Err())
		}
		return env, ErrIncomplete
	}
	return env, nil
}

// anyLanded reports whether any attempted op left a write behind — applied, or
// committed with an unconfirmed outcome (see OpLanded).
func anyLanded(items []ResultItem) bool {
	for _, item := range items {
		if OpLanded(item) {
			return true
		}
	}
	return false
}

// ErrIncomplete is returned when a multi-operation apply finished with a
// conflict, a failure, or operations that were not attempted. The envelope
// carries the per-operation outcomes.
var ErrIncomplete = errors.New("mutation incomplete")

// CodeInvalidInput is the envelope error code for a plan whose local input
// failed validation (missing file, malformed URL) before any write.
const CodeInvalidInput = "invalid_input"

// firstInvalid reports the first operation marked invalid, or nil.
func firstInvalid(ops []Op) *Error {
	for _, op := range ops {
		if op.InvalidReason != "" {
			return &Error{Code: CodeInvalidInput, Message: op.InvalidReason}
		}
	}
	return nil
}

// Summarize counts operations for the plan preview.
func Summarize(ops []Op) PlanSummary {
	summary := PlanSummary{Selected: len(ops)}
	for _, op := range ops {
		if op.InvalidReason != "" {
			summary.Invalid++
			continue
		}
		if len(op.Changes) == 0 {
			summary.NoOp++
		} else {
			summary.Planned++
		}
		if op.Destructive {
			summary.Destructive++
		}
	}
	return summary
}

func apply(op Op) (string, any, error) {
	if op.Apply == nil {
		return "failed", "missing apply function", errors.New("missing apply function")
	}
	return op.Apply()
}

// reasonText renders a result reason for human output. Reasons carry a machine
// code for agents, so a structured reason must not print as a raw Go map: when
// it supplies a "message", that is the human form.
func reasonText(reason any) string {
	switch value := reason.(type) {
	case nil:
		return ""
	case string:
		return value
	case map[string]any:
		if message, ok := value["message"].(string); ok {
			return message
		}
		return fmt.Sprintf("%v", value)
	default:
		return fmt.Sprintf("%v", value)
	}
}

// Rows renders the envelope's operations/results into prioritized display lines
// (failures and destructive ops first). The cli adapter prints these.
func Rows(env Envelope) []string {
	type row struct {
		priority int
		text     string
	}
	destructive := make(map[string]bool, len(env.Plan.Operations))
	for _, op := range env.Plan.Operations {
		destructive[op.ID] = op.Destructive
	}
	rows := []row{}
	if env.Result != nil {
		for _, item := range env.Result.Items {
			p := 3
			switch item.Status {
			case "failed":
				p = 0
			case "conflict":
				p = 1
			case "not_attempted":
				p = 2
			}
			if destructive[item.OpID] && p > 2 {
				p = 2
			}
			line := fmt.Sprintf("  [%s] %s", item.Status, item.Key)
			if reason := reasonText(item.Reason); reason != "" {
				line += " — " + reason
			}
			rows = append(rows, row{priority: p, text: line})
		}
	} else {
		for _, op := range env.Plan.Operations {
			status := "planned"
			p := 2
			if len(op.Changes) == 0 {
				status = "no_op"
				p = 3
			}
			if op.Destructive {
				status = "destructive"
				p = 0
			}
			rows = append(rows, row{priority: p, text: fmt.Sprintf("  [%s] %s %s", status, op.Kind, op.Key)})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].priority < rows[j].priority })
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].text
	}
	return out
}
