// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Per-item outcomes of an `items enrich` run. Every queued item ends in one
// class, and the classes stay distinct: not_found means every consulted
// provider answered and none had it; incomplete means some answered and
// others could not be consulted; lookup_failed means no provider answered;
// and a title match the guards refused (guarded) is never applied.

package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Outcome classes.
const (
	enrichOutcomeResolved = "resolved"
	enrichOutcomeNotFound = "not_found"
	// enrichOutcomeIncomplete is an item at least one provider answered
	// without resolving it, while another could not be consulted (it failed
	// or was unavailable). It is never cached as a negative answer.
	enrichOutcomeIncomplete   = "incomplete"
	enrichOutcomeLookupFailed = "lookup_failed"
	enrichOutcomeAmbiguous    = "ambiguous"
	enrichOutcomeGuarded      = "guarded"
	// enrichOutcomeSkipped is an item the run did not look up: it lacks the
	// identifier the category needs, or the provider was disabled.
	enrichOutcomeSkipped = "skipped"
)

// enrichOutcome is one item's result in one category. The skipped list in
// the envelope holds the outcomes that are neither resolved nor failed.
type enrichOutcome struct {
	Key          string               `json:"key"`
	Title        string               `json:"title"`
	Category     string               `json:"category"`
	Outcome      string               `json:"outcome,omitempty"`
	Source       string               `json:"source,omitempty"`
	CandidateDOI string               `json:"candidate_doi,omitempty"`
	Reason       string               `json:"reason"`
	AnsweredBy   []string             `json:"answered_by,omitempty"`
	NotConsulted []enrichNotConsulted `json:"not_consulted,omitempty"`
	Failures     []enrichFailure      `json:"failures,omitempty"`
}

// enrichNotConsulted names a provider an incomplete item could not get an
// answer from.
type enrichNotConsulted struct {
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
}

// enrichFailure names one provider that could not answer for an item.
type enrichFailure struct {
	Provider    string `json:"provider"`
	Status      int    `json:"status,omitempty"`
	RateLimited bool   `json:"rate_limited,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
	Error       string `json:"error"`
}

// enrichFailuresFrom lists the provider failures inside err. A failure that
// does not name its provider (the PubMed path) is attributed to fallback.
func enrichFailuresFrom(err error, fallback string) []enrichFailure {
	var failures []enrichFailure
	walkEnrichErrors(err, func(leaf error) {
		failure := enrichFailure{Provider: fallback, Error: leaf.Error()}
		var lookup *enrichLookupError
		if errors.As(leaf, &lookup) {
			failure.Provider = lookup.Provider
			failure.Status = lookup.Status
			failure.RateLimited = lookup.RateLimited
			failure.Unavailable = lookup.Unavailable
		} else if status := enrichFailureStatus(leaf); status != 0 {
			failure.Status = status
			failure.RateLimited = status == http.StatusTooManyRequests
		}
		failures = append(failures, failure)
	})
	return failures
}

// enrichNotConsultedFrom names the providers inside err and why each could
// not be consulted.
func enrichNotConsultedFrom(err error) []enrichNotConsulted {
	var out []enrichNotConsulted
	walkEnrichErrors(err, func(leaf error) {
		var lookup *enrichLookupError
		if errors.As(leaf, &lookup) {
			out = append(out, enrichNotConsulted{Provider: lookup.Provider, Reason: lookup.Cause()})
			return
		}
		out = append(out, enrichNotConsulted{Provider: "provider", Reason: leaf.Error()})
	})
	return out
}

// walkEnrichErrors calls visit for every leaf of a joined error tree.
func walkEnrichErrors(err error, visit func(error)) {
	if err == nil {
		return
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, inner := range multi.Unwrap() {
			walkEnrichErrors(inner, visit)
		}
		return
	}
	visit(err)
}

// enrichFailureStatus reads an HTTP status from a failure: the typed status
// first, then a status in the message for errors built from text.
func enrichFailureStatus(err error) int {
	var lookup *enrichLookupError
	if errors.As(err, &lookup) && lookup.Status != 0 {
		return lookup.Status
	}
	var status *httpStatusError
	if errors.As(err, &status) {
		return status.Code
	}
	if match := enrichProviderStatusRE.FindStringSubmatch(err.Error()); match != nil {
		code, _ := strconv.Atoi(match[1])
		return code
	}
	return 0
}

// enrichJoinNames lists names as "A", "A and B", "A, B and C".
func enrichJoinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// enrichIncompleteReason says what the answering providers said and which
// ones could not be consulted, for example "no match at CrossRef; OpenAlex
// and Semantic Scholar not consulted".
func enrichIncompleteReason(answer string, answeredBy []string, notConsulted []enrichNotConsulted) string {
	missing := make([]string, 0, len(notConsulted))
	for _, n := range notConsulted {
		missing = append(missing, n.Provider)
	}
	return fmt.Sprintf("%s at %s; %s not consulted", answer, enrichJoinNames(answeredBy), enrichJoinNames(missing))
}

// enrichOutcomeCounts tallies outcomes by class.
func enrichOutcomeCounts(outcomes []enrichOutcome) map[string]int {
	counts := map[string]int{}
	for _, o := range outcomes {
		counts[o.Outcome]++
	}
	return counts
}

// enrichAnswered reports whether any item got an answer from a provider:
// resolved, not found, incomplete (some provider answered), refused by a
// guard, or ambiguous. An item skipped for lack of an identifier was never
// looked up and answers nothing.
func enrichAnswered(outcomes []enrichOutcome) bool {
	for _, o := range outcomes {
		switch o.Outcome {
		case enrichOutcomeResolved, enrichOutcomeNotFound, enrichOutcomeIncomplete, enrichOutcomeGuarded, enrichOutcomeAmbiguous:
			return true
		}
	}
	return false
}

// enrichOutcomeSummary groups the incomplete and failed items by category and
// reason, one clause per group, so a 58-item run reports a handful of
// clauses instead of one line per item. Per-item detail stays in
// journal.outcomes.
func enrichOutcomeSummary(outcomes []enrichOutcome) string {
	type group struct {
		category, outcome, reason string
	}
	counts := map[group]int{}
	var order []group
	for _, o := range outcomes {
		if o.Outcome != enrichOutcomeIncomplete && o.Outcome != enrichOutcomeLookupFailed {
			continue
		}
		reason := strings.ReplaceAll(o.Reason, "\n", "; ")
		g := group{o.Category, o.Outcome, reason}
		if counts[g] == 0 {
			order = append(order, g)
		}
		counts[g]++
	}
	sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
	clauses := make([]string, 0, len(order))
	for _, g := range order {
		verb := "could not be looked up"
		if g.outcome == enrichOutcomeIncomplete {
			verb = "incomplete"
		}
		clauses = append(clauses, fmt.Sprintf("%s: %d item(s) %s: %s", g.category, counts[g], verb, g.reason))
	}
	return strings.Join(clauses, "; ")
}

// enrichTopReason is the most common reason among outcomes of one class.
func enrichTopReason(outcomes []enrichOutcome, class string) string {
	counts := map[string]int{}
	best := ""
	for _, o := range outcomes {
		if o.Outcome != class {
			continue
		}
		counts[o.Reason]++
		if counts[o.Reason] > counts[best] {
			best = o.Reason
		}
	}
	return best
}

// renderEnrichOutcomes prints the per-item classes after the plan in human
// mode. JSON callers read the same facts from journal.outcomes,
// journal.providers and journal.lookup_cache.
func renderEnrichOutcomes(out io.Writer, outcomes []enrichOutcome, providers map[string]enrichProviderStats, cache enrichCacheSummary) {
	counts := enrichOutcomeCounts(outcomes)
	incomplete := fmt.Sprintf("%d incomplete", counts[enrichOutcomeIncomplete])
	if reason := enrichTopReason(outcomes, enrichOutcomeIncomplete); reason != "" {
		incomplete += " (" + reason + ")"
	}
	line := fmt.Sprintf("Lookups: %d resolved · %d not found · %s · %d failed · %d guarded · %d ambiguous · %d skipped",
		counts[enrichOutcomeResolved], counts[enrichOutcomeNotFound], incomplete, counts[enrichOutcomeLookupFailed],
		counts[enrichOutcomeGuarded], counts[enrichOutcomeAmbiguous], counts[enrichOutcomeSkipped])
	if cache.Mode == enrichCacheModeOff {
		line += " · lookup cache off"
	} else {
		line += fmt.Sprintf(" · %d answer(s) from the lookup cache", cache.Hits)
	}
	fmt.Fprintln(out, SanitizeForTerminal(line))
	// Refused candidates are the items a person can act on; the rest are in
	// journal.outcomes.
	shown := 0
	for _, o := range outcomes {
		if o.Outcome != enrichOutcomeGuarded && o.Outcome != enrichOutcomeAmbiguous {
			continue
		}
		if shown == 50 {
			fmt.Fprintln(out, "  … more in --json output (journal.outcomes)")
			break
		}
		shown++
		line := fmt.Sprintf("  %s %s: %s", o.Key, o.Outcome, o.Reason)
		if o.CandidateDOI != "" && !strings.Contains(o.Reason, o.CandidateDOI) {
			line += " (candidate " + o.CandidateDOI + ")"
		}
		fmt.Fprintln(out, SanitizeForTerminal(line))
	}
	for _, id := range []string{providerCrossRef, providerOpenAlex, providerSemanticScholar, enrichProviderUnpaywall, enrichProviderOpenCitations, enrichProviderPubMed} {
		st, ok := providers[id]
		if !ok || (st.Retries == 0 && st.RateLimited == 0) {
			continue
		}
		fmt.Fprintf(out, "  %s: %d request(s), %d retried, %d rate-limited\n", id, st.Requests, st.Retries, st.RateLimited)
	}
}
