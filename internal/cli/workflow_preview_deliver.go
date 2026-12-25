// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "fmt"

// previewDeliverSink returns the sink a command may deliver to. A step of a
// workflow preview gets stdout in place of its --deliver file or webhook: the
// run is the unit of approval, and a post cannot be taken back. The withheld
// scheme is kept for the step report. Every other command keeps its sink, also
// under --dry-run.
func (e *workflowRunCreateEvidence) previewDeliverSink(sink DeliverSink) DeliverSink {
	if e == nil || !e.preview || sink.Scheme == "" || sink.Scheme == "stdout" {
		return sink
	}
	e.withheldDeliver = sink.Scheme
	return DeliverSink{Scheme: "stdout"}
}

// deliveryWithheld reports whether this step's --deliver sink was withheld.
func (e *workflowRunCreateEvidence) deliveryWithheld() bool {
	return e != nil && e.withheldDeliver != ""
}

// withheldDeliverReason is the step report's note on a withheld delivery. It
// names only the scheme; the step's args already hold the target.
func (e *workflowRunCreateEvidence) withheldDeliverReason() string {
	if !e.deliveryWithheld() {
		return ""
	}
	return fmt.Sprintf("--deliver %s runs only on apply", e.withheldDeliver)
}
