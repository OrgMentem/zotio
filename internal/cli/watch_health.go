// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// watchHealthMonitor tracks health findings across successful watch sync cycles.
// previous drives stdout drift reporting and always advances. acked tracks the
// finding set the webhook has acknowledged and advances only after a 2xx
// delivery, so a failed POST cannot consume a new-finding alert.
type watchHealthMonitor struct {
	enabled         bool
	preset          string
	kinds           []string
	webhook         string
	flags           *rootFlags
	previous        map[string]Finding
	baseline        bool
	acked           map[string]Finding
	ackedBaseline   bool
	pendingBaseline map[string]Finding
	// retractions is non-nil only with --health-check-retractions; it lives
	// for the watch process so each DOI costs one CrossRef request per TTL.
	retractions *watchRetractionCache
	// preprints is non-nil only with --health-check-preprints; it lives for
	// the watch process, backed by a recheck cache in the state directory.
	preprints *watchPreprintMonitor
	// scope is the --health-scope cohort, re-resolved every cycle against the
	// freshly synced store so collection membership changes are picked up.
	scope scopeSpec
	// skips is the previous successful cycle's skip set by kind; run logs a
	// skip only when it appears, changes, or clears.
	skips map[string]healthSkip
}

// watchHealthScopeError marks a cohort resolution failure so run reports it
// as a scope error rather than a check error.
type watchHealthScopeError struct{ err error }

func (e watchHealthScopeError) Error() string { return e.err.Error() }

// setScope parses --health-scope once at startup; a bad expression is a
// usage error before the first cycle.
func (m *watchHealthMonitor) setScope(expr string) error {
	spec, err := parseScopeSpec(expr)
	if err != nil {
		return usageErr(fmt.Errorf("invalid --health-scope: %w", err))
	}
	m.scope = spec
	return nil
}

// scopeExpr is the cohort expression carried in the webhook payload.
func (m *watchHealthMonitor) scopeExpr() string {
	if m.scope.Type == "" || m.scope.Type == "library" {
		return "library"
	}
	return m.scope.expr()
}

// watchRetractionCacheTTL bounds how often watch re-asks CrossRef about one
// DOI; retraction notices change on a scale of days, not sync intervals.
const watchRetractionCacheTTL = 24 * time.Hour

type watchRetractionCacheEntry struct {
	notices    []crossrefUpdateNotice
	registered bool
	checkedAt  time.Time
}

// watchRetractionCache stores successful CrossRef lookups by lowercased
// normalized DOI: DOIs are case-insensitive, so case variants share one
// request. Failed lookups are never stored, so they are retried on the next
// cycle; an expired entry still answers lastKnown until a refresh succeeds.
type watchRetractionCache struct {
	entries map[string]watchRetractionCacheEntry
	now     func() time.Time
}

func (c *watchRetractionCache) lookup(doi string) ([]crossrefUpdateNotice, bool, bool) {
	e, ok := c.entries[strings.ToLower(doi)]
	if !ok || c.now().Sub(e.checkedAt) >= watchRetractionCacheTTL {
		return nil, false, false
	}
	return e.notices, e.registered, true
}

func (c *watchRetractionCache) lastKnown(doi string) ([]crossrefUpdateNotice, bool, bool) {
	e, ok := c.entries[strings.ToLower(doi)]
	if !ok {
		return nil, false, false
	}
	return e.notices, e.registered, true
}

func (c *watchRetractionCache) store(doi string, notices []crossrefUpdateNotice, registered bool) {
	c.entries[strings.ToLower(doi)] = watchRetractionCacheEntry{notices: notices, registered: registered, checkedAt: c.now()}
}

// enableRetractionCheck turns on the per-cycle CrossRef retraction check.
func (m *watchHealthMonitor) enableRetractionCheck(on bool) {
	if m == nil || !on {
		return
	}
	m.retractions = &watchRetractionCache{entries: map[string]watchRetractionCacheEntry{}, now: time.Now}
}

// watchHealthWebhookPayload is the drift notification contract for --health-webhook.
type watchHealthWebhookPayload struct {
	CycleAt       time.Time     `json:"cycle_at"`
	Preset        string        `json:"preset"`
	Scope         string        `json:"scope"`
	New           []Finding     `json:"new"`
	ResolvedCount int           `json:"resolved_count"`
	Totals        healthSummary `json:"totals"`
}

// newWatchHealthMonitorWithContext validates the webhook URL against the
// caller's context so a stalled DNS lookup cannot block watch startup.
func newWatchHealthMonitorWithContext(ctx context.Context, flags *rootFlags, enabled bool, presetRaw string, webhook string) (*watchHealthMonitor, error) {
	preset := strings.ToLower(strings.TrimSpace(presetRaw))
	if preset == "" {
		preset = "quick"
	}
	kinds, ok := healthPresets[preset]
	if !ok {
		return nil, usageErr(fmt.Errorf("invalid --health-for %q: must be quick, citation, systematic-review, vault, or all", presetRaw))
	}
	webhook = strings.TrimSpace(webhook)
	if enabled && webhook != "" {
		if err := validateExternalHTTPURLWithContext(ctx, webhook, false); err != nil {
			return nil, usageErr(fmt.Errorf("invalid --health-webhook: %w", err))
		}
	}
	return &watchHealthMonitor{
		enabled:  enabled,
		preset:   preset,
		kinds:    kinds,
		webhook:  webhook,
		flags:    flags,
		previous: map[string]Finding{},
		acked:    map[string]Finding{},
	}, nil
}

// run performs best-effort health reporting without affecting watch sync liveness.
func (m *watchHealthMonitor) run(ctx context.Context, cmd *cobra.Command, cycleAt time.Time) {
	if m == nil || !m.enabled || ctx.Err() != nil {
		return
	}
	if m.preprints != nil {
		m.preprints.cmd = cmd
	}
	report, err := m.report(ctx)
	// A stopped check is partial: it reports nothing and keeps the baselines.
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		var serr watchHealthScopeError
		if errors.As(err, &serr) {
			fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s scope error: %v\n", cycleAt.Format(time.RFC3339), serr.err)
			return
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s check error: %v\n", cycleAt.Format(time.RFC3339), err)
		return
	}

	current := watchHealthFindingSet(report.Findings)
	firstCycle := !m.baseline
	resolvedCount := 0
	quiet := m.flags != nil && m.flags.quiet
	stdout := cmd.OutOrStdout()
	if quiet {
		stdout = io.Discard
	}
	// printed collects the unreported publications stdout actually showed.
	var printed []Finding
	printNew := func(f Finding) {
		_, err := fmt.Fprintf(stdout, "[health] new %s %s %s %q\n", f.Severity, f.Kind, watchHealthFindingDisplayKey(f), watchHealthFindingTitle(f))
		if err == nil && !quiet && m.preprints.unreported(f) {
			printed = append(printed, f)
		}
	}
	if !m.baseline {
		m.baseline = true
		fmt.Fprintf(stdout, "[health] baseline %s total=%d critical=%d high=%d info=%d skipped=%d\n", m.preset, report.Summary.Total, report.Summary.Critical, report.Summary.High, report.Summary.Info, len(report.Skipped))
		// A publication is news until it is reported once, so the baseline
		// does not absorb it.
		for _, f := range report.Findings {
			if m.preprints.unreported(f) {
				printNew(f)
			}
		}
	} else {
		for _, f := range report.Findings {
			if watchHealthFindingIsNew(f, m.previous) || (m.webhook == "" && m.preprints.unreported(f)) {
				printNew(f)
			}
		}
		for key := range m.previous {
			if _, ok := current[key]; !ok {
				resolvedCount++
			}
		}
		fmt.Fprintf(stdout, "[health] resolved_count %d\n", resolvedCount)
	}
	// With a webhook, only its 2xx counts as the report.
	if m.webhook == "" {
		m.markPreprintsReported(cmd, cycleAt, printed)
	}
	m.previous = current
	m.reportSkipTransitions(cmd, cycleAt, report.Skipped)

	if m.webhook != "" {
		if firstCycle {
			// Keep the first observation as the baseline even if its POST
			// fails. Later cycles can report changes relative to this snapshot
			// without calling it acknowledged before a 2xx response.
			m.pendingBaseline = current
			var unreported []Finding
			for _, f := range report.Findings {
				if m.preprints.unreported(f) {
					unreported = append(unreported, f)
				}
			}
			if err := m.deliverWebhook(ctx, cmd, cycleAt, unreported, 0, report.Summary); err == nil {
				m.acked = current
				m.ackedBaseline = true
				m.pendingBaseline = nil
				m.markPreprintsReported(cmd, cycleAt, unreported)
			}
			return
		}
		baseline := m.acked
		if !m.ackedBaseline {
			baseline = m.pendingBaseline
		}
		var webhookNew []Finding
		webhookResolved := 0
		for _, f := range report.Findings {
			if watchHealthFindingIsNew(f, baseline) || m.preprints.unreported(f) {
				webhookNew = append(webhookNew, f)
			}
		}
		for key := range baseline {
			if _, ok := current[key]; !ok {
				webhookResolved++
			}
		}
		if err := m.deliverWebhook(ctx, cmd, cycleAt, webhookNew, webhookResolved, report.Summary); err == nil {
			m.acked = current
			m.ackedBaseline = true
			m.pendingBaseline = nil
			m.markPreprintsReported(cmd, cycleAt, webhookNew)
		}
	}
}

// markPreprintsReported saves the reported marks. A failed save keeps them in
// memory for the next cycle.
func (m *watchHealthMonitor) markPreprintsReported(cmd *cobra.Command, cycleAt time.Time, delivered []Finding) {
	if err := m.preprints.markReported(m.flags, delivered); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s preprint report mark not saved, so a restart may report it again: %v\n", cycleAt.Format(time.RFC3339), err)
	}
}

// reportSkipTransitions logs a skip on stderr when its kind first appears or
// its precondition/detail changes, and once when it clears. A skip that
// persists unchanged (such as an off-by-default check) is not repeated, but a
// lookup failure in a later cycle is never silent.
func (m *watchHealthMonitor) reportSkipTransitions(cmd *cobra.Command, cycleAt time.Time, skipped []healthSkip) {
	stamp := cycleAt.Format(time.RFC3339)
	current := make(map[string]healthSkip, len(skipped))
	for _, s := range skipped {
		current[s.Kind] = s
		if prev, ok := m.skips[s.Kind]; ok && prev.Precondition == s.Precondition && prev.Detail == s.Detail {
			continue
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s skipped %s (%s): %s\n", stamp, s.Kind, s.Precondition, s.Detail)
	}
	var cleared []string
	for kind := range m.skips {
		if _, ok := current[kind]; !ok {
			cleared = append(cleared, kind)
		}
	}
	slices.Sort(cleared)
	if m.flags != nil && m.flags.quiet {
		cleared = nil
	}
	for _, kind := range cleared {
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s skip cleared %s\n", stamp, kind)
	}
	m.skips = current
}

// report reuses library-health internals over the local synced store.
func (m *watchHealthMonitor) report(ctx context.Context) (healthReport, error) {
	rawDB, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return healthReport{}, fmt.Errorf("opening database: %w", err)
	}
	if rawDB == nil {
		return healthReport{}, fmt.Errorf("library health: local store is not synced; run '%s' first", syncCommandFor("zotio sync"))
	}
	defer rawDB.Close()
	db := localQueryStore{Store: rawDB}

	var syncedAt *time.Time
	if _, lastSynced, _, err := db.GetSyncState("items"); err == nil && !lastSynced.IsZero() {
		ls := lastSynced
		syncedAt = &ls
	}
	healthCtx := &healthContext{
		src:    FindingSource{Kind: "local", SyncedAt: syncedAt},
		preset: m.preset,
		flags:  m.flags,
	}
	scope := scopeResult{All: true, Expr: "library"}
	var scopeSet map[string]bool
	if m.scope.Type != "" && m.scope.Type != "library" {
		scope, err = resolveScopeLive(ctx, m.flags, db, m.scope)
		if err != nil {
			return healthReport{}, watchHealthScopeError{err: err}
		}
		if scope.Precondition != "" {
			return healthReport{}, watchHealthScopeError{err: fmt.Errorf("%s: %s", scope.Expr, scope.PreconditionDetail)}
		}
		scopeSet = make(map[string]bool, len(scope.Keys))
		for _, k := range scope.Keys {
			scopeSet[k] = true
		}
	}
	if m.retractions == nil {
		report, err := assembleHealthReport(ctx, db, healthCtx, m.preset, m.kinds, "", scope)
		if err != nil {
			return report, err
		}
		return m.withPreprintCheck(ctx, db, scopeSet, report)
	}
	// retracted_item runs outside assembleHealthReport here: the one-shot
	// runner drops every finding when any lookup fails, but a long-running
	// watch must keep alerting on the DOIs that did resolve.
	kinds := slices.DeleteFunc(slices.Clone(m.kinds), func(k string) bool { return k == "retracted_item" })
	report, err := assembleHealthReport(ctx, db, healthCtx, m.preset, kinds, "", scope)
	if err != nil {
		return report, err
	}
	httpClient := &http.Client{Timeout: enrichTimeout(m.flags.timeout)}
	check, err := runRetractionCheckCached(ctx, db, httpClient, 0, "", m.retractions, scopeSet)
	if err != nil {
		return report, fmt.Errorf("health check retracted_item: %w", err)
	}
	findings := filterFindingsByScope(retractionHealthFindings(check.Findings, healthCtx.src), scopeSet)
	report.Checks = append(report.Checks, healthCheckRun{Kind: "retracted_item", Ran: true, Count: len(findings)})
	report.Summary.add(sevCritical, len(findings))
	report.Summary.Total = report.Summary.Critical + report.Summary.High + report.Summary.Info
	report.allFindings = append(report.allFindings, findings...)
	report.Findings = append(report.Findings, findings...)
	sortHealthFindings(report.allFindings)
	sortHealthFindings(report.Findings)
	report.RemediationPlan = buildHealthRemediationPlan(report.Findings)
	if len(check.Errors) > 0 {
		details := make([]string, 0, len(check.Errors))
		for _, e := range check.Errors {
			details = append(details, e.Error)
		}
		report.Skipped = append(report.Skipped, healthSkip{
			Kind:         "retracted_item",
			Precondition: "external_crossref",
			Detail:       fmt.Sprintf("CrossRef retraction checking encountered %d lookup error(s); failed DOIs keep their last known result and are retried next cycle: %s", len(check.Errors), strings.Join(details, "; ")),
			Remediation: []healthRemediation{
				{Action: "retry_check_retractions", Command: "zotio library health --for " + m.preset + " --check-retractions"},
			},
		})
	}
	return m.withPreprintCheck(ctx, db, scopeSet, report)
}

// deliverWebhook posts the compact drift payload using the shared delivery webhook conventions.
// It reports delivery success to run so the acknowledged baseline advances
// only on a 2xx: a failed POST retains the alert for the next cycle.
func (m *watchHealthMonitor) deliverWebhook(ctx context.Context, cmd *cobra.Command, cycleAt time.Time, newFindings []Finding, resolvedCount int, totals healthSummary) error {
	if newFindings == nil {
		newFindings = []Finding{}
	}
	payload := watchHealthWebhookPayload{
		CycleAt:       cycleAt,
		Preset:        m.preset,
		Scope:         m.scopeExpr(),
		New:           newFindings,
		ResolvedCount: resolvedCount,
		Totals:        totals,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s webhook payload error: %v\n", cycleAt.Format(time.RFC3339), err)
		return err
	}
	if err := deliverWebhook(ctx, m.webhook, body, false); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[health] %s webhook delivery error: %v\n", cycleAt.Format(time.RFC3339), err)
		return err
	}
	return nil
}

// watchHealthFindingSet indexes findings by the stable health taxonomy identity.
func watchHealthFindingSet(findings []Finding) map[string]Finding {
	out := make(map[string]Finding, len(findings))
	for _, f := range findings {
		out[watchHealthFindingKey(f)] = f
	}
	return out
}

// watchHealthFindingKey preserves (kind,item_key), with grouped evidence keys
// for aggregate findings. Identities are persisted in health baselines: a
// change here needs canonicalHealthIdentity or watchHealthLegacyFindingKey to
// keep matching what older releases wrote. Watch itself keeps them in memory.
func watchHealthFindingKey(f Finding) string {
	if f.ItemKey != "" {
		// One item can own several broken attachments, and the finding names
		// the PARENT so the repair command can consume it. Without the
		// attachment key the second broken child of one parent collapses
		// into the first, and watch reports one fewer new/resolved than the
		// health summary counts.
		if attachment := sqlStringValue(f.Evidence["attachment"]); attachment != "" {
			return f.Kind + "\x00item\x00" + f.ItemKey + "\x00attachment\x00" + attachment
		}
		// A retraction that follows an expression of concern is news.
		if status := sqlStringValue(f.Evidence["status"]); f.Kind == "retracted_item" && status != "" {
			return f.Kind + "\x00item\x00" + f.ItemKey + "\x00status\x00" + status
		}
		return f.Kind + "\x00item\x00" + f.ItemKey
	}
	// A standalone attachment's path and reason change while it stays the
	// same broken file.
	if attachment := sqlStringValue(f.Evidence["attachment"]); attachment != "" {
		return f.Kind + "\x00attachment\x00" + attachment
	}
	group := sqlStringValue(f.Evidence["group"])
	value := sqlStringValue(f.Evidence["value"])
	if f.Kind == "duplicate_candidates" && group == "title" {
		// value is MIN(title), whose case follows the members.
		return f.Kind + "\x00group\x00title\x00" + sqliteLower(value) + "\x00type\x00" + f.identityType
	}
	if group != "" || value != "" {
		return f.Kind + "\x00group\x00" + group + "\x00" + value
	}
	canonical := sqlStringValue(f.Evidence["canonical"])
	if canonical != "" {
		// canonical is the most frequent spelling, which can change.
		return f.Kind + "\x00canonical\x00" + normalizeTagAuditName(canonical)
	}
	data, err := json.Marshal(f.Evidence)
	if err == nil && len(data) > 0 {
		return f.Kind + "\x00evidence\x00" + string(data)
	}
	return f.Kind
}

// sqliteLower folds case as SQLite's LOWER does (ASCII only), so two title
// groups the duplicate query keeps apart never share an identity.
func sqliteLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// watchHealthLegacyFindingKey returns the coarser identity an older release
// wrote for f, which did not record the retraction status or the item type of a
// title group, or "" when there is none. A baseline holding it cannot tell, so
// the finding stays known; the next write records the precise identity.
func watchHealthLegacyFindingKey(f Finding) string {
	switch {
	case f.Kind == "retracted_item" && f.ItemKey != "" && sqlStringValue(f.Evidence["status"]) != "":
		return f.Kind + "\x00item\x00" + f.ItemKey
	case f.Kind == "duplicate_candidates" && sqlStringValue(f.Evidence["group"]) == "title":
		return f.Kind + "\x00group\x00title\x00" + sqliteLower(sqlStringValue(f.Evidence["value"]))
	default:
		return ""
	}
}

// canonicalHealthIdentity rewrites a stored identity of an older release to
// today's spelling where the stored text alone allows it.
func canonicalHealthIdentity(identity string) string {
	parts := strings.Split(identity, "\x00")
	switch {
	case len(parts) == 3 && parts[0] == "tag_drift" && parts[1] == "canonical":
		return parts[0] + "\x00canonical\x00" + normalizeTagAuditName(parts[2])
	case len(parts) == 4 && parts[0] == "duplicate_candidates" && parts[1] == "group" && parts[2] == "title":
		return strings.Join(parts[:3], "\x00") + "\x00" + sqliteLower(parts[3])
	case len(parts) == 3 && parts[1] == "evidence":
		var evidence struct {
			Attachment string `json:"attachment"`
		}
		if json.Unmarshal([]byte(parts[2]), &evidence) == nil && evidence.Attachment != "" {
			return parts[0] + "\x00attachment\x00" + evidence.Attachment
		}
	}
	return identity
}

// watchHealthFindingDisplayKey turns the diff identity into a concise human
// token. A group value or tag is library text, so it is made safe to print.
func watchHealthFindingDisplayKey(f Finding) string {
	if f.ItemKey != "" {
		return f.ItemKey
	}
	group := sqlStringValue(f.Evidence["group"])
	value := sqlStringValue(f.Evidence["value"])
	if group != "" || value != "" {
		if value == "" {
			return sanitizeForTerminal(group)
		}
		if group == "" {
			return sanitizeForTerminal(value)
		}
		return sanitizeForTerminal(group + ":" + value)
	}
	if canonical := sqlStringValue(f.Evidence["canonical"]); canonical != "" {
		return sanitizeForTerminal(canonical)
	}
	return "-"
}

// watchHealthFindingTitle supplies a quoted label for item and grouped health lines.
func watchHealthFindingTitle(f Finding) string {
	if f.Title != "" {
		return f.Title
	}
	switch f.Kind {
	case "duplicate_candidates", "doi_title_mismatch":
		group := sqlStringValue(f.Evidence["group"])
		value := sqlStringValue(f.Evidence["value"])
		if group != "" || value != "" {
			return strings.Trim(group+"="+value, "=")
		}
	case "tag_drift":
		if canonical := sqlStringValue(f.Evidence["canonical"]); canonical != "" {
			return "canonical tag " + canonical
		}
	}
	return ""
}
