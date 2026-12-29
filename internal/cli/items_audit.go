// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/store"
)

// --- shared --scope adoption ---
//
// `items audit`, `items enrich`, `items summarize` and `vault sync` all pick an
// item cohort out of the synced local store, so they reach the one grammar in
// scope.go instead of each growing its own selection dialect. The flag's help
// text and defaults live beside that grammar (scopeFlagUsage and friends in
// scope.go); these are the resolution helpers the four share. They live here
// because `items audit` is the read that defines the work queues, and this file
// already hosts the selection SQL the audit/enrich pair shares
// (enrichCollectionFilterArgs, the citation predicates, sqlStringValue).

// scopeSelection is a resolved cohort in the form these commands consume: an
// allow-set of item keys. A nil Keys map means unrestricted, which is what both
// `--scope library` and an absent --scope produce, so an unscoped run keeps
// taking exactly the query path it took before --scope existed.
type scopeSelection struct {
	Expr  string
	Type  string
	Value string
	Keys  map[string]bool
}

func (s scopeSelection) restricted() bool { return s.Keys != nil }

// allows reports cohort membership. A nil Keys map admits every key, so callers
// can filter with one predicate instead of branching on restricted() first.
func (s scopeSelection) allows(key string) bool {
	return s.Keys == nil || s.Keys[key]
}

// queryLimit drops the SQL LIMIT for a query whose rows still have to pass the
// cohort filter: LIMIT would cut rows before the filter runs and report fewer
// items than the cohort actually holds.
func (s scopeSelection) queryLimit(limit int) int {
	if s.restricted() {
		return 0
	}
	return limit
}

// resolveScopeSelection is the single adoption point for --scope across these
// four commands. An empty expr means no --scope and yields an unrestricted
// selection.
//
// An intersection (`collection:KEY AND tag:NAME`) resolves to the keys every
// arm holds, so a command filters a work queue to the exact cohort without
// knowing the expression had arms.
//
// saved-search:KEY is evaluated by Zotero and has no local mirror, so it is
// executed through the desktop local API. When that API is unavailable it
// refuses through the shared precondition_unmet emitter rather than operating
// on an empty cohort. That holds for a saved search used as one arm of an
// intersection too.
func resolveScopeSelection(cmd *cobra.Command, flags *rootFlags, capability string, db localQueryStore, expr string) (scopeSelection, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return scopeSelection{}, nil
	}
	spec, err := parseScopeSpec(expr)
	if err != nil {
		return scopeSelection{}, usageErr(err)
	}
	result, err := resolveScopeLive(cmd.Context(), flags, db, spec)
	if err != nil {
		return scopeSelection{}, err
	}
	if result.Precondition != "" {
		return scopeSelection{}, scopePreconditionErr(cmd.Context(), cmd.OutOrStdout(), flags, capability, result)
	}
	sel := scopeSelection{Expr: result.Expr, Type: result.Type, Value: spec.Value}
	if !result.All {
		sel.Keys = make(map[string]bool, len(result.Keys))
		for _, key := range result.Keys {
			sel.Keys[key] = true
		}
	}
	return sel, nil
}

// scopeSugarFlag pairs one of a command's own cohort flags with the scope
// expression it means. Both spellings stay supported — README.md, SKILL.md and
// docs/ document the older one — but a run that sets both and means two
// different cohorts is a caller bug: silently preferring either would operate on
// a set the author never asked for.
type scopeSugarFlag struct {
	name string
	set  bool
	// expr is empty when the grammar has no arm for this flag, which makes the
	// combination unreconcilable rather than merely disagreeing.
	expr string
}

// scopeSugarFor lowers a bespoke cohort flag to its scope expression.
func scopeSugarFor(name, scopeType, value string) scopeSugarFlag {
	value = strings.TrimSpace(value)
	if value == "" {
		return scopeSugarFlag{name: name}
	}
	return scopeSugarFlag{name: name, set: true, expr: scopeType + ":" + value}
}

// collectionScopeExpr is reconcileScopeFlags for a command whose --collection
// means --scope collection:KEY. It lowers a lone --collection too, so a mistyped
// key is refused by the scope resolver (exit 3) instead of selecting nothing and
// reading as a clean collection.
func collectionScopeExpr(scopeExpr, collection string) (string, error) {
	sugar := scopeSugarFor("collection", "collection", collection)
	expr, err := reconcileScopeFlags(scopeExpr, sugar)
	if err == nil && expr == "" {
		expr = sugar.expr
	}
	return expr, err
}

// reconcileScopeFlags returns the effective scope expression for a run. It is
// empty when --scope was absent, which leaves the bespoke flags on the query
// path they already had. A bespoke flag agrees with an intersection that names
// the same cohort as one of its arms, because that scope already requires it.
func reconcileScopeFlags(scopeExpr string, sugar ...scopeSugarFlag) (string, error) {
	scopeExpr = strings.TrimSpace(scopeExpr)
	if scopeExpr == "" {
		return "", nil
	}
	for _, s := range sugar {
		if !s.set {
			continue
		}
		if s.expr == "" {
			return "", usageErr(fmt.Errorf("--%s cannot be combined with --scope: the scope grammar has no --%s arm, so the two selections cannot be reconciled; select the whole cohort with --scope, or drop --scope and keep --%s", s.name, s.name, s.name))
		}
		if s.expr != scopeExpr {
			if scopeHasArm(scopeExpr, s.expr) {
				continue
			}
			hint := "pass one of them"
			if strings.Contains(scopeExpr, scopeAndToken) {
				hint = fmt.Sprintf("pass one of them, or name %s as an arm of --scope", s.expr)
			}
			return "", usageErr(fmt.Errorf("--%s and --scope disagree: --%s selects %q while --scope selects %q; %s", s.name, s.name, s.expr, scopeExpr, hint))
		}
	}
	return scopeExpr, nil
}

// scopeHasArm reports whether scopeExpr is an intersection with armExpr as one
// of its arms. An expression that does not parse has no arms; the command's
// own parse refuses it with the grammar error.
func scopeHasArm(scopeExpr, armExpr string) bool {
	spec, err := parseScopeSpec(scopeExpr)
	if err != nil || spec.Type != scopeTypeIntersection {
		return false
	}
	for _, arm := range spec.Arms {
		if arm.expr() == armExpr {
			return true
		}
	}
	return false
}

// scopedAuditRows runs a work-queue query and narrows it to the cohort. The
// cohort filter runs in Go rather than as a SQL IN-list because a cohort has no
// size ceiling while SQLite's bound-variable count does (enrichKeyChunkSize
// exists for the same reason), so the LIMIT has to move after the filter.
func scopedAuditRows(sel scopeSelection, limit int, query func(int) ([]map[string]any, error)) ([]map[string]any, error) {
	rows, err := query(sel.queryLimit(limit))
	if err != nil {
		return nil, err
	}
	if !sel.restricted() {
		return rows, nil
	}
	return applyEnrichQueueLimit(filterEnrichRowsByKeys(rows, sel.Keys), limit), nil
}

type itemsAuditSummary struct {
	// TopLevelItems is the denominator every count below is measured against.
	// Without it the counts read as fractions of an unstated whole.
	TopLevelItems   int       `json:"top_level_items"`
	MissingPDF      int       `json:"missing_pdf"`
	MissingAbstract int       `json:"missing_abstract"`
	MissingDOI      int       `json:"missing_doi"`
	MissingTags     int       `json:"missing_tags"`
	MissingCitation int       `json:"missing_citation"`
	Findings        []Finding `json:"findings"`
}

// items audit is intentionally report-shaped rather than a list read: its JSON
// payload contains named check arrays and summary counters, plus findings. The
// generated command reference documents this and journal show as explicit
// exceptions from the {meta, results} envelope used by ordinary reads.
func newItemsAuditCmd(flags *rootFlags) *cobra.Command {
	var flagMissingPDF bool
	var flagMissingAbstract bool
	var flagMissingDOI bool
	var flagMissingTags bool
	var flagCitations bool
	var flagLimit int
	var flagVerifyFiles bool
	var flagScope string
	var flagDuplicateAttachmentBytes bool

	cmd := &cobra.Command{
		Use:         "audit",
		Short:       "Audit locally synced items for missing metadata and PDFs",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := refuseEmptySelectors(cmd, "scope"); err != nil {
				return err
			}
			// The file check replaces the report, so another check named
			// beside it would be dropped and read as passed.
			if flagVerifyFiles {
				var others []string
				for _, check := range []struct {
					set  bool
					flag string
				}{
					{flagMissingPDF, "--missing-pdf"},
					{flagMissingAbstract, "--missing-abstract"},
					{flagMissingDOI, "--missing-doi"},
					{flagMissingTags, "--missing-tags"},
					{flagCitations, "--missing-citation"},
					{flagDuplicateAttachmentBytes, "--duplicate-attachment-bytes"},
				} {
					if check.set {
						others = append(others, check.flag)
					}
				}
				if len(others) > 0 {
					return usageErr(fmt.Errorf("--verify-files cannot be combined with %s; run it on its own", strings.Join(others, ", ")))
				}
			}
			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			if rawDB == nil {
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			sel, err := resolveScopeSelection(cmd, flags, "items audit", db, flagScope)
			if err != nil {
				return err
			}

			if flagVerifyFiles {
				return runVerifyAttachmentFiles(cmd, db, flags, flagLimit, sel)
			}

			// One shape per flag set: piped output and --json both give the
			// object form; only a terminal (or --plain/--csv) gets the
			// human form.
			asObject := wantsJSONEnvelope(cmd.OutOrStdout(), flags)

			checks := selectedItemsAuditChecks(flagMissingPDF, flagMissingAbstract, flagMissingDOI, flagMissingTags, flagCitations, sel)
			if flagDuplicateAttachmentBytes {
				checks = append(checks, duplicateAttachmentBytesAuditCheck(sel))
			}
			if len(checks) == 0 {
				// The summary is a set of counters with no tabular form.
				if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
					return err
				}
				summary, err := itemsAuditSummaryForScope(cmd.Context(), db, sel)
				if err != nil {
					return fmt.Errorf("querying item audit summary: %w", err)
				}
				if asObject {
					summary.Findings = []Finding{}
					data, err := json.Marshal(summary)
					if err != nil {
						return err
					}
					return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
				}
				if flags.quiet {
					return nil
				}
				return printItemsAuditSummary(cmd, summary)
			}

			if len(checks) > 1 && !asObject {
				// Several check arrays in one document have no tabular form.
				if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
					return err
				}
			}
			results := make(map[string][]map[string]any, len(checks))
			for _, check := range checks {
				rows, err := check.query(cmd.Context(), db, flagLimit)
				if err != nil {
					return fmt.Errorf("querying %s: %w", check.name, err)
				}
				results[check.name] = rows
			}
			if asObject {
				out := make(map[string]any, len(results)+1)
				for _, check := range checks {
					out[check.name] = results[check.name]
				}
				findings := itemsAuditFindingsForChecks(checks, results)
				scopeFindingCommands(flags, findings)
				out["findings"] = findings
				data, err := json.Marshal(out)
				if err != nil {
					return err
				}
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			if len(checks) == 1 {
				data, err := json.Marshal(results[checks[0].name])
				if err != nil {
					return err
				}
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			data, err := json.Marshal(results)
			if err != nil {
				return err
			}
			return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
		},
	}
	cmd.Flags().BoolVar(&flagMissingPDF, "missing-pdf", false, "List items that should have an attached PDF but do not")
	cmd.Flags().BoolVar(&flagMissingAbstract, "missing-abstract", false, "List items with no abstract")
	cmd.Flags().BoolVar(&flagMissingDOI, "missing-doi", false, "List journal articles, conference papers, and preprints with no DOI")
	cmd.Flags().BoolVar(&flagMissingTags, "missing-tags", false, "List items with no tags")
	cmd.Flags().BoolVar(&flagCitations, "missing-citation", false, "List citeable items missing core citation fields (creators, title, date, venue)")
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Maximum number of items per category (0 = no limit)")
	cmd.Flags().BoolVar(&flagVerifyFiles, "verify-files", false, "Check each local PDF attachment for a readable PDF header (one local-API lookup per attachment)")
	cmd.Flags().BoolVar(&flagDuplicateAttachmentBytes, "duplicate-attachment-bytes", false, "List groups of stored attachments that share a Zotero-registered MD5 (candidate duplicates; never deletes)")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)

	return cmd
}

type itemsAuditCheck struct {
	name  string
	query func(context.Context, localQueryStore, int) ([]map[string]any, error)
}

// selectedItemsAuditChecks binds the requested checks to one resolved cohort.
// The cohort is baked into each closure so every check narrows through the same
// scopedAuditRows path and the per-check limit keeps applying to the cohort
// rather than to the whole library.
func selectedItemsAuditChecks(missingPDF, missingAbstract, missingDOI, missingTags, missingCitation bool, sel scopeSelection) []itemsAuditCheck {
	checks := make([]itemsAuditCheck, 0, 5)
	if missingPDF {
		checks = append(checks, itemsAuditCheck{name: "missing_pdf", query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
			return scopedAuditRows(sel, limit, func(queryLimit int) ([]map[string]any, error) {
				return queryMissingPDFItems(ctx, db, "", queryLimit, "")
			})
		}})
	}
	if missingAbstract {
		checks = append(checks, itemsAuditCheck{name: "missing_abstract", query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
			return scopedAuditRows(sel, limit, func(queryLimit int) ([]map[string]any, error) {
				return queryMissingAbstractItems(ctx, db, queryLimit, "")
			})
		}})
	}
	if missingDOI {
		checks = append(checks, itemsAuditCheck{name: "missing_doi", query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
			return scopedAuditRows(sel, limit, func(queryLimit int) ([]map[string]any, error) {
				return queryMissingDOIItems(ctx, db, queryLimit, "")
			})
		}})
	}
	if missingTags {
		checks = append(checks, itemsAuditCheck{name: "missing_tags", query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
			return scopedAuditRows(sel, limit, func(queryLimit int) ([]map[string]any, error) {
				return queryMissingTagsItems(ctx, db, queryLimit)
			})
		}})
	}
	// Citation-readiness check — items that cannot be cited
	// because a core field is missing.
	if missingCitation {
		checks = append(checks, itemsAuditCheck{name: "missing_citation", query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
			return scopedAuditRows(sel, limit, func(queryLimit int) ([]map[string]any, error) {
				return queryCitationIncompleteItems(ctx, db, queryLimit, "")
			})
		}})
	}
	return checks
}

func itemsAuditFindingsForChecks(checks []itemsAuditCheck, results map[string][]map[string]any) []Finding {
	findings := make([]Finding, 0)
	for _, check := range checks {
		if check.name == duplicateAttachmentBytesKind {
			for _, group := range results[check.name] {
				findings = append(findings, duplicateAttachmentBytesFinding(group, FindingSource{Kind: "local"}))
			}
			continue
		}
		for _, row := range results[check.name] {
			finding := Finding{
				Kind:     check.name,
				Severity: itemsAuditFindingSeverity(check.name),
				ItemKey:  sqlStringValue(row["key"]),
				Title:    sqlStringValue(row["title"]),
				Source:   FindingSource{Kind: "local"},
			}
			// Subject enrichment skips an item without a DOI.
			if check.name != "missing_tags" || normalizeDOI(sqlStringValue(row["doi"])) != "" {
				finding.Autofixable = itemsAuditFindingAutofixable(check.name)
				finding.RecommendedAction = itemsAuditFindingAction(check.name)
			}
			evidence := map[string]any{}
			for _, field := range []string{"item_type", "doi", "date_added", "missing"} {
				if value := sqlStringValue(row[field]); value != "" {
					evidence[field] = value
				}
			}
			if len(evidence) > 0 {
				finding.Evidence = evidence
			}
			findings = append(findings, finding)
		}
	}
	return findings
}

func itemsAuditFindingSeverity(kind string) string {
	switch kind {
	case "missing_doi", "missing_pdf", "missing_citation":
		return sevHigh
	default:
		return sevInfo
	}
}

func itemsAuditFindingAutofixable(kind string) bool {
	switch kind {
	case "missing_doi", "missing_pdf", "missing_abstract", "missing_citation", "missing_tags":
		return true
	default:
		return false
	}
}

func itemsAuditFindingAction(kind string) *RecommendedAction {
	switch kind {
	case "missing_doi":
		return &RecommendedAction{Command: "zotio items enrich --missing-doi --keys-from -"}
	case "missing_pdf":
		return &RecommendedAction{Command: "zotio items enrich --missing-pdf --keys-from -"}
	case "missing_abstract":
		return &RecommendedAction{Command: "zotio items enrich --missing-abstract --keys-from -"}
	case "missing_citation":
		return &RecommendedAction{Command: "zotio items enrich --missing-citation --keys-from -"}
	case "missing_tags":
		return &RecommendedAction{Command: "zotio items enrich --missing-subjects --keys-from -"}
	default:
		return nil
	}
}

// libraryTopLevelItemsPredicate is defined in library_health.go, the shared
// home for "how many items does this library have" — see its doc comment.
// Attachments, notes and annotations cannot carry an abstract, a DOI or tags,
// so counting them made every denominator meaningless — a 928-item library
// reported 4018 "missing tags", mostly PDFs.

// liveTopLevelItemsPredicate is the population of every item-level audit
// and count: the library's top-level items, without those zotio trashed since
// the last sync (the mirror keeps their live row until then).
var liveTopLevelItemsPredicate = libraryTopLevelItemsPredicate + `
	AND ` + store.ItemNotTrashedSQL("resources")

// itemsAuditSummaryForScope keeps the unscoped summary on its folded
// single-scan aggregate below. A scoped summary cannot use it: the cohort is a
// key set, not a SQL predicate, and an IN-list sized to an arbitrary cohort
// would exceed SQLite's bound-variable ceiling. It counts exactly the rows the
// list mode returns for the same cohort, so a summary counter can never
// disagree with the list that explains it.
func itemsAuditSummaryForScope(ctx context.Context, db localQueryStore, sel scopeSelection) (itemsAuditSummary, error) {
	if !sel.restricted() {
		return queryItemsAuditSummary(ctx, db)
	}
	topLevel, err := db.QueryRawContext(ctx, `
SELECT id AS key
FROM resources
WHERE resource_type = 'items'
	AND `+liveTopLevelItemsPredicate)
	if err != nil {
		return itemsAuditSummary{}, err
	}
	summary := itemsAuditSummary{TopLevelItems: len(filterEnrichRowsByKeys(topLevel, sel.Keys))}
	counters := []struct {
		into  *int
		query func(int) ([]map[string]any, error)
	}{
		{&summary.MissingPDF, func(limit int) ([]map[string]any, error) { return queryMissingPDFItems(ctx, db, "", limit, "") }},
		{&summary.MissingAbstract, func(limit int) ([]map[string]any, error) { return queryMissingAbstractItems(ctx, db, limit, "") }},
		{&summary.MissingDOI, func(limit int) ([]map[string]any, error) { return queryMissingDOIItems(ctx, db, limit, "") }},
		{&summary.MissingTags, func(limit int) ([]map[string]any, error) { return queryMissingTagsItems(ctx, db, limit) }},
		{&summary.MissingCitation, func(limit int) ([]map[string]any, error) { return queryCitationIncompleteItems(ctx, db, limit, "") }},
	}
	for _, counter := range counters {
		rows, err := scopedAuditRows(sel, 0, counter.query)
		if err != nil {
			return itemsAuditSummary{}, err
		}
		*counter.into = len(rows)
	}
	return summary, nil
}

func queryItemsAuditSummary(ctx context.Context, db localQueryStore) (itemsAuditSummary, error) {
	missingPDF, err := queryMissingPDFCount(ctx, db)
	if err != nil {
		return itemsAuditSummary{}, err
	}
	// Fold the three single-row predicate counts
	// (abstract/DOI/tags) into one table scan with conditional aggregation
	// instead of three separate COUNT scans. The PDF count keeps its own query
	// because it needs the attachment anti-join; the DOI predicate uses the
	// indexed item_type column.
	rows, err := db.QueryRawContext(ctx, `
SELECT
	COUNT(*) AS top_level_items,
	COUNT(CASE WHEN json_extract(data, '$.data.abstractNote') IS NULL OR TRIM(json_extract(data, '$.data.abstractNote')) = '' THEN 1 END) AS missing_abstract,
	COUNT(CASE WHEN item_type IN ('journalArticle', 'conferencePaper', 'preprint')
		AND (json_extract(data, '$.data.DOI') IS NULL OR TRIM(json_extract(data, '$.data.DOI')) = '') THEN 1 END) AS missing_doi,
	COUNT(CASE WHEN COALESCE(json_array_length(json_extract(data, '$.data.tags')), 0) = 0 THEN 1 END) AS missing_tags,
	COUNT(CASE WHEN `+citationIncompletePredicate+` THEN 1 END) AS missing_citation
FROM resources
WHERE resource_type = 'items'
	AND `+liveTopLevelItemsPredicate)
	if err != nil {
		return itemsAuditSummary{}, err
	}
	var topLevel, missingAbstract, missingDOI, missingTags, missingCitation int
	if len(rows) > 0 {
		topLevel = sqlIntValue(rows[0]["top_level_items"])
		missingAbstract = sqlIntValue(rows[0]["missing_abstract"])
		missingDOI = sqlIntValue(rows[0]["missing_doi"])
		missingTags = sqlIntValue(rows[0]["missing_tags"])
		missingCitation = sqlIntValue(rows[0]["missing_citation"])
	}
	return itemsAuditSummary{
		TopLevelItems:   topLevel,
		MissingPDF:      missingPDF,
		MissingAbstract: missingAbstract,
		MissingDOI:      missingDOI,
		MissingTags:     missingTags,
		MissingCitation: missingCitation,
	}, nil
}

func printItemsAuditSummary(cmd *cobra.Command, summary itemsAuditSummary) error {
	// State the denominator: the counts below are otherwise fractions of an
	// unstated whole, and the store holds several times more rows than items.
	fmt.Fprintf(cmd.OutOrStdout(), "Scope: %d top-level items\n", summary.TopLevelItems)
	rows := [][]string{
		{"missing-pdf", strconv.Itoa(summary.MissingPDF)},
		{"missing-abstract", strconv.Itoa(summary.MissingAbstract)},
		{"missing-doi", strconv.Itoa(summary.MissingDOI)},
		{"missing-tags", strconv.Itoa(summary.MissingTags)},
		{"missing-citation", strconv.Itoa(summary.MissingCitation)},
	}
	return renderColumns(cmd.OutOrStdout(), []string{"check", "count"}, rows)
}

func queryMissingAbstractItems(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + liveTopLevelItemsPredicate + `
	AND (json_extract(data, '$.data.abstractNote') IS NULL OR TRIM(json_extract(data, '$.data.abstractNote')) = '')`
	// Let items enrich scope missing-abstract candidates to a collection.
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC`
	return queryItemsAuditRows(ctx, db, query, limit, args...)
}

func queryMissingDOIItems(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + liveTopLevelItemsPredicate + `
	AND item_type IN ('journalArticle', 'conferencePaper', 'preprint')
	AND (json_extract(data, '$.data.DOI') IS NULL OR TRIM(json_extract(data, '$.data.DOI')) = '')`
	// Let items enrich scope missing-DOI candidates to a collection.
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC`
	return queryItemsAuditRows(ctx, db, query, limit, args...)
}

// queryMissingTagsItems is the unscoped untagged queue used by `items audit`
// and `library health`, which report library-wide.
func queryMissingTagsItems(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
	return queryMissingTagsItemsScoped(ctx, db, limit, "")
}

// queryMissingTagsItemsScoped adds the collection predicate `items enrich`
// needs: --collection lowers to a scope the enrich queue must honour, and a
// queue that ignored it would tag items outside the named collection.
func queryMissingTagsItemsScoped(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + liveTopLevelItemsPredicate + `
	AND COALESCE(json_array_length(json_extract(data, '$.data.tags')), 0) = 0`
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC`
	return queryItemsAuditRows(ctx, db, query, limit, args...)
}

// queryMissingTagsItemsForKeys narrows the untagged queue to named keys. It
// must reproduce the unkeyed predicate exactly — including
// libraryTopLevelItemsPredicate — or a child attachment named in a key set
// would join the queue and get subject tags of its own.
func queryMissingTagsItemsForKeys(ctx context.Context, db localQueryStore, limit int, collection string, keys []string) ([]map[string]any, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	json_extract(data, '$.data.DOI') AS doi,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + liveTopLevelItemsPredicate + `
	AND COALESCE(json_array_length(json_extract(data, '$.data.tags')), 0) = 0`
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
	AND id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)
ORDER BY date_added DESC`
	for _, key := range keys {
		args = append(args, key)
	}
	return queryItemsAuditRows(ctx, db, query, limit, args...)
}

func queryItemsAuditRows(ctx context.Context, db localQueryStore, query string, limit int, args ...any) ([]map[string]any, error) {
	if limit > 0 {
		query += `
LIMIT ?`
		args = append(args, limit)
	}
	return db.QueryRawContext(ctx, query, args...)
}

func enrichCollectionFilterArgs(query *string, dataExpr string, collection string) []any {
	if collection == "" {
		return nil
	}
	*query += `
	AND EXISTS (SELECT 1 FROM json_each(json_extract(` + dataExpr + `,'$.data.collections')) WHERE value = ?)`
	return []any{collection}
}

func firstCount(rows []map[string]any) int {
	if len(rows) == 0 {
		return 0
	}
	return sqlIntValue(rows[0]["count"])
}

func sqlIntValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case int32:
		return int(n)
	case float64:
		return int(n)
	case float32:
		return int(n)
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	default:
		return 0
	}
}

func sqlStringValue(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", s)
	}
}

// citationVenueFields maps a citeable item type to the one Zotero field that
// carries its venue. The field name differs per type and only journalArticle
// has publicationTitle: conferencePaper has proceedingsTitle, preprint has
// repository, book has publisher and bookSection has bookTitle. Testing the
// wrong field name flags every item of that type forever, because Zotero never
// stores a field its type does not define. One table therefore generates both
// the SQL predicate and the missing-field annotation so the two can never drift.
var citationVenueFields = map[string]string{
	"journalArticle":  "publicationTitle",
	"conferencePaper": "proceedingsTitle",
	"preprint":        "repository",
	"book":            "publisher",
	"bookSection":     "bookTitle",
}

// citationRenderFields maps an item type to the fields a reference needs to
// PRINT completely, as opposed to the fields it needs to be identified. Only
// types whose Zotero schema defines them appear: journalArticle and
// conferencePaper carry volume, issue and pages, and bookSection carries volume
// and pages but has no issue.
//
// These deliberately do NOT enter citationIncompletePredicate. A blank volume
// is not evidence of a defect: an article-number journal such as PLOS ONE has
// no volume and no page range, a conference paper usually has no volume, and a
// book section in a single-volume book has none either. Measured on a
// 1216-item library, requiring them locally would flag 20 of 20 conference
// papers and 29 of 30 book sections - the same "field the type never fills"
// error the venue arm used to make. Only the provider can tell a missing
// volume from a volume that does not exist, so these are measured by
// `items enrich --validate` against CrossRef and filled by the fixer, never
// asserted by a local predicate that gates CI.
var citationRenderFields = map[string][]string{
	"journalArticle":  {"volume", "issue", "pages"},
	"conferencePaper": {"volume", "issue", "pages"},
	"bookSection":     {"volume", "pages"},
}

// citationRenderTypes is citationRenderFields in a fixed order, so generated
// SQL is byte-identical between processes.
func citationRenderTypes() []string {
	types := make([]string, 0, len(citationRenderFields))
	for itemType := range citationRenderFields {
		types = append(types, itemType)
	}
	sort.Strings(types)
	return types
}

// citationRenderBlankPredicate matches a DOI-bearing item of a render-field
// type with at least one of those fields empty. It selects the FIXER's work
// queue, never a health finding: over-selecting here costs one provider lookup
// and a recorded skip, whereas over-selecting in a check would gate CI on a
// field the venue never had.
func citationRenderBlankPredicate() string {
	var arms []string
	for _, itemType := range citationRenderTypes() {
		var blanks []string
		for _, field := range citationRenderFields[itemType] {
			blanks = append(blanks, "TRIM(COALESCE(json_extract(data, '$.data."+field+"'), '')) = ''")
		}
		arms = append(arms, "(json_extract(data, '$.data.itemType') = '"+itemType+"' AND ("+strings.Join(blanks, " OR ")+"))")
	}
	return `(
	TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')) <> ''
	AND (` + strings.Join(arms, "\n\t\tOR ") + `)
)`
}

// citationVenueTypes is citationVenueFields in a fixed order, so every
// generated SQL string is byte-identical between processes.
func citationVenueTypes() []string {
	types := make([]string, 0, len(citationVenueFields))
	for itemType := range citationVenueFields {
		types = append(types, itemType)
	}
	sort.Strings(types)
	return types
}

// citationVenueExpr is the SQL for the venue value of whichever type the row
// holds, and citationVenueFieldExpr is the SQL for that field's name. Both are
// empty strings for a type with no venue field, which is how the predicate
// below excludes such types from the venue arm.
func citationVenueExpr(valueOfField func(string) string) string {
	var b strings.Builder
	b.WriteString("CASE json_extract(data, '$.data.itemType')")
	for _, itemType := range citationVenueTypes() {
		b.WriteString("\n\t\tWHEN '" + itemType + "' THEN " + valueOfField(citationVenueFields[itemType]))
	}
	b.WriteString("\n\t\tELSE '' END")
	return b.String()
}

func citationVenueValueSQL() string {
	return citationVenueExpr(func(field string) string {
		return "TRIM(COALESCE(json_extract(data, '$.data." + field + "'), ''))"
	})
}

func citationVenueFieldSQL() string {
	return citationVenueExpr(func(field string) string { return "'" + field + "'" })
}

// citationDateFields lists the data fields that hold an item's date: `date`
// itself plus the type-specific fields Zotero maps to it. The title's list is
// savedSearchTextFields["title"].
var citationDateFields = []string{"date", "dateDecided", "dateEnacted", "issueDate"}

// citationExemptTypes lists, per core field, the item types that are not held
// to it: legal sources are cited by name and need no author, and Zotero's
// podcast type had no date field before its schema added one, so users of those
// versions cannot fill it.
var citationExemptTypes = map[string][]string{
	"creators": {"bill", "case", "hearing", "statute"},
	"date":     {"podcast"},
}

// citationRequiredSQL is true for a row whose item type is held to field.
func citationRequiredSQL(field string) string {
	return "COALESCE(json_extract(data, '$.data.itemType'), '') NOT IN ('" + strings.Join(citationExemptTypes[field], "', '") + "')"
}

// citationTextSQL is the SQL for the first non-blank value among fields.
func citationTextSQL(fields []string) string {
	values := make([]string, len(fields))
	for i, field := range fields {
		values[i] = "NULLIF(TRIM(COALESCE(json_extract(data, '$.data." + field + "'), '')), '')"
	}
	return "COALESCE(" + strings.Join(values, ", ") + ", '')"
}

// citationIncompletePredicate matches citeable items missing a core citation
// field. Shared by the audit summary scan and the
// --missing-citation listing so the count and the list never drift.
var citationIncompletePredicate = `(
	(` + citationRequiredSQL("creators") + `
		AND COALESCE(json_array_length(json_extract(data, '$.data.creators')), 0) = 0)
	OR ` + citationTextSQL(savedSearchTextFields["title"]) + ` = ''
	OR (` + citationRequiredSQL("date") + ` AND ` + citationTextSQL(citationDateFields) + ` = '')
	OR (` + citationVenueFieldSQL() + ` <> '' AND ` + citationVenueValueSQL() + ` = '')
)`

// queryCitationIncompleteItems lists citeable items missing core citation fields,
// annotating each row with the specific fields it lacks. Pass a collection to
// scope the queue for `items enrich --missing-citation --collection`.
func queryCitationIncompleteItems(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	return queryCitationRows(ctx, db, citationIncompletePredicate, limit, collection)
}

// queryCitationEnrichCandidates is the FIXER's work queue: everything the check
// reports, plus DOI-bearing items whose render fields are blank. It is
// deliberately wider than the check, because the fixer verifies every candidate
// against CrossRef before proposing anything - an item whose venue simply has
// no volume yields a recorded skip, not a finding. Widening the check the same
// way would gate CI on a field the venue never had.
func queryCitationEnrichCandidates(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	return queryCitationRows(ctx, db, "("+citationIncompletePredicate+"\n\tOR "+citationRenderBlankPredicate()+")", limit, collection)
}

func queryCitationRows(ctx context.Context, db localQueryStore, predicate string, limit int, collection string) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	` + citationTextSQL(savedSearchTextFields["title"]) + ` AS title,
	json_extract(data, '$.data.itemType') AS item_type,
	COALESCE(json_array_length(json_extract(data, '$.data.creators')), 0) AS n_creators,
	` + citationTextSQL(citationDateFields) + ` AS date,
	` + citationVenueValueSQL() + ` AS venue,
	` + citationVenueFieldSQL() + ` AS venue_field,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + liveTopLevelItemsPredicate + `
	AND ` + predicate
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC`
	rows, err := queryItemsAuditRows(ctx, db, query, limit, args...)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any{
			"key":       sqlStringValue(r["key"]),
			"title":     sqlStringValue(r["title"]),
			"item_type": sqlStringValue(r["item_type"]),
			"missing":   strings.Join(citationMissingFields(r), ", "),
			// date_added carries the same ordering key every peer queue
			// selects, so a mixed-category enrich queue sorts consistently.
			"date_added": sqlStringValue(r["date_added"]),
		})
	}
	return out, nil
}

// citationMissingFields returns the core citation fields absent from a row
// produced by queryCitationIncompleteItems.
func citationMissingFields(r map[string]any) []string {
	var missing []string
	required := func(field string) bool {
		return !slices.Contains(citationExemptTypes[field], sqlStringValue(r["item_type"]))
	}
	if sqlIntValue(r["n_creators"]) == 0 && required("creators") {
		missing = append(missing, "creators")
	}
	if sqlStringValue(r["title"]) == "" {
		missing = append(missing, "title")
	}
	if sqlStringValue(r["date"]) == "" && required("date") {
		missing = append(missing, "date")
	}
	if field := sqlStringValue(r["venue_field"]); field != "" && sqlStringValue(r["venue"]) == "" {
		missing = append(missing, field)
	}
	return missing
}

// runVerifyAttachmentFiles resolves each PDF path via the local API and
// checks the file header without parsing the entire document.
//
// --scope narrows this to the PDF children of the cohort's items and to the PDFs
// the cohort holds themselves. Ignoring the cohort here would silently stat
// the whole library after the operator asked for one collection.
func runVerifyAttachmentFiles(cmd *cobra.Command, db localQueryStore, flags *rootFlags, limit int, sel scopeSelection) error {
	c, err := flags.newClient()
	if err != nil {
		return err
	}
	return runVerifyAttachmentFilesWithClient(cmd, db, flags, c, limit, sel)
}

func runVerifyAttachmentFilesWithClient(cmd *cobra.Command, db localQueryStore, flags *rootFlags, c *client.Client, limit int, sel scopeSelection) error {
	if !isLocalZoteroAPI(c.BaseURL) {
		return refuseVerifyAttachmentFiles(cmd, flags,
			fmt.Sprintf("configured base URL %q is not the Zotero desktop local API", cliutil.RedactURL(c.BaseURL)))
	}
	probePath := brokenAttachmentProbe()
	if _, probeErr := c.ProbeGet(probePath); probeErr != nil {
		return refuseVerifyAttachmentFiles(cmd, flags,
			"Zotero desktop local API is not reachable: "+localAPIRequestFailure("GET", probePath, probeErr))
	}
	attachments, err := queryPDFAttachments(cmd.Context(), db, sel.queryLimit(limit))
	if err != nil {
		return fmt.Errorf("querying PDF attachments: %w", err)
	}
	if sel.restricted() {
		attachments = applyEnrichQueueLimit(filterAttachmentRowsByScope(attachments, sel), limit)
	}
	broken := make([]map[string]any, 0)
	for _, a := range attachments {
		key := sqlStringValue(a["key"])
		path, reason, statusErr := attachmentFileStatusWithError(c, key)
		if statusErr != nil {
			return classifyAPIError(fmt.Errorf("resolving attachment %s file status: %w", key, statusErr), flags)
		}
		if reason == "" {
			continue
		}
		broken = append(broken, map[string]any{
			"key":    key,
			"parent": sqlStringValue(a["parent"]),
			// The shared finding builder decides between a runnable repair
			// and manual prose by the parent's DOI. Dropping it here made
			// every audit finding manual while the identical health finding
			// carried the command.
			"parent_doi": sqlStringValue(a["parent_doi"]),
			// md5 carries the never-downloaded / vanished distinction to the
			// shared builder, which picks the remedy from it.
			"md5":    sqlStringValue(a["md5"]),
			"name":   sqlStringValue(a["name"]),
			"path":   path,
			"reason": reason,
		})
	}
	if flags.quiet {
		return nil
	}
	out := cmd.OutOrStdout()
	// Same shapes as the metadata checks: piped output and --json give the
	// object, --csv and --plain the rows.
	asObject := wantsJSONEnvelope(out, flags)
	if asObject || flags.csv || flags.plain {
		var payload any = broken
		if asObject {
			findings := brokenAttachmentFindings(broken)
			scopeFindingCommands(flags, findings)
			payload = map[string]any{
				"checked":  len(attachments),
				"broken":   broken,
				"findings": findings,
			}
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return printOutputWithFlags(out, json.RawMessage(data), flags)
	}
	fmt.Fprintf(out, "Checked %d PDF attachment(s); %d missing or unusable on disk.\n", len(attachments), len(broken))
	for _, b := range broken {
		fmt.Fprintf(out, "  [%s] %s — %s (%s)\n", sqlStringValue(b["reason"]), sqlStringValue(b["key"]), sanitizeForTerminal(sqlStringValue(b["name"])), sanitizeForTerminal(sqlStringValue(b["path"])))
	}
	return nil
}

func refuseVerifyAttachmentFiles(cmd *cobra.Command, flags *rootFlags, detail string) error {
	out := cmd.OutOrStdout()
	if flags != nil && flags.quiet {
		out = nil
	}
	return emitPreconditionUnmetWithRemediation(
		out,
		flags,
		"items audit",
		preconditionLiveLocalAPI,
		detail,
		remediationFor(cmd.Context(), flags, preconditionLiveLocalAPI),
	)
}

// brokenAttachmentFindings renders the `items audit --verify-files` rows through
// the same builder `library health` uses. Two producers of one finding kind
// must not disagree about its item key or its fixer.
func brokenAttachmentFindings(broken []map[string]any) []Finding {
	findings := make([]Finding, 0, len(broken))
	for _, b := range broken {
		findings = append(findings, brokenAttachmentFinding(b,
			sqlStringValue(b["path"]), sqlStringValue(b["reason"]),
			FindingSource{Kind: "local"}))
	}
	return findings
}

// localAPIRequestFailure reports a known method and relative path without
// repeating the absolute request URL carried by net/url transport errors.
func localAPIRequestFailure(method, path string, err error) string {
	cause := err
	var urlErr *url.Error
	for errors.As(cause, &urlErr) {
		cause = urlErr.Err
	}
	return fmt.Sprintf("%s %s failed: %v", method, path, cause)
}

func attachmentFileStatusWithError(c *client.Client, key string) (path, reason string, err error) {
	fileURL, ok, err := fetchAttachmentFileURLError(c, key)
	if err != nil {
		return "", "", err
	}
	if !ok || fileURL == "" {
		return "", "unresolved", nil
	}
	path = fileURLToPath(fileURL)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return path, "missing", nil
	case err != nil:
		return path, "unreadable", nil
	case !info.Mode().IsRegular():
		// In particular, do not block opening a named pipe.
		return path, "not-a-file", nil
	case info.Size() == 0:
		return path, "empty", nil
	}
	// Match import pdf: allow leading bytes before the PDF signature.
	head, err := readFileHead(path, 1024)
	if err != nil {
		return path, "unreadable", nil
	}
	if !bytes.Contains(head, []byte("%PDF-")) {
		return path, "not-a-pdf", nil
	}
	return path, "", nil
}

// queryPDFAttachments lists PDF attachments that should have a local file
// (excludes linked_url web bookmarks).
func queryPDFAttachments(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.parentItem') AS parent,
	(SELECT json_extract(p.data, '$.data.DOI') FROM resources p
		WHERE p.resource_type = 'items' AND p.id = json_extract(resources.data, '$.data.parentItem')) AS parent_doi,
	COALESCE(json_extract(data, '$.data.filename'), json_extract(data, '$.data.title'), '') AS name,
	-- md5 is the only local signal that separates a file that never existed
	-- from one that existed and vanished. Zotero sets it once the bytes are
	-- in the storage remote, so NULL means no copy was ever uploaded and an
	-- open-access re-fetch is the only route; non-NULL means a real file is
	-- recoverable from storage and Unpaywall would substitute a different PDF.
	COALESCE(json_extract(data, '$.data.md5'), '') AS md5,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND json_extract(data, '$.data.itemType') = 'attachment'
	AND json_extract(data, '$.data.contentType') = 'application/pdf'
	AND COALESCE(json_extract(data, '$.data.linkMode'), '') IN ('imported_file', 'linked_file', 'imported_url')
	AND ` + store.ItemNotTrashedSQL("resources") + `
ORDER BY date_added DESC`
	return queryItemsAuditRows(ctx, db, query, limit)
}

// filterAttachmentRowsByScope narrows attachment rows to the cohort: those whose
// parent is in it, and those it names themselves. A collection, tag or item
// scope can select an attachment directly, above all one without a parent.
func filterAttachmentRowsByScope(rows []map[string]any, sel scopeSelection) []map[string]any {
	filtered := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if sel.allows(sqlStringValue(row["parent"])) || sel.allows(sqlStringValue(row["key"])) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

// duplicateAttachmentBytesKind names the stored-attachment MD5 check in both
// `items audit` and `library health`.
const duplicateAttachmentBytesKind = "duplicate_attachment_bytes"

// duplicateAttachmentBytesAuditCheck reports MD5 groups whose members belong
// to the cohort. The limit caps groups, not attachments.
func duplicateAttachmentBytesAuditCheck(sel scopeSelection) itemsAuditCheck {
	return itemsAuditCheck{name: duplicateAttachmentBytesKind, query: func(ctx context.Context, db localQueryStore, limit int) ([]map[string]any, error) {
		rows, err := queryStoredAttachmentsWithMD5(ctx, db)
		if err != nil {
			return nil, err
		}
		// A restricted cohort never holds "", so standalone attachments drop out.
		groups := groupDuplicateAttachmentBytes(rows, sel.allows)
		if limit > 0 && len(groups) > limit {
			groups = groups[:limit]
		}
		return groups, nil
	}}
}

// queryStoredAttachmentsWithMD5 lists attachments whose bytes Zotero stores
// (imported_file, imported_url) and for which Zotero registered an MD5. Linked
// files are excluded: Zotero never records a checksum it can trust for bytes
// it does not hold, and deleting one frees no storage. The byte size comes
// from the API's links.enclosure.length and is NULL when the mirror lacks it.
func queryStoredAttachmentsWithMD5(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
	return db.QueryRawContext(ctx, `
SELECT
	a.id AS key,
	COALESCE(a.parent_key, '') AS parent,
	COALESCE(json_extract(p.data, '$.data.title'), '') AS parent_title,
	COALESCE(json_extract(a.data, '$.data.filename'), json_extract(a.data, '$.data.title'), '') AS filename,
	json_extract(a.data, '$.data.linkMode') AS link_mode,
	json_extract(a.data, '$.data.md5') AS md5,
	json_extract(a.data, '$.links.enclosure.length') AS size
FROM resources a
LEFT JOIN resources p ON p.resource_type = 'items' AND p.id = a.parent_key
WHERE a.resource_type = 'items'
	AND a.item_type = 'attachment'
	AND COALESCE(json_extract(a.data, '$.data.linkMode'), '') IN ('imported_file', 'imported_url')
	AND TRIM(COALESCE(json_extract(a.data, '$.data.md5'), '')) <> ''
	AND `+store.ItemNotTrashedSQL("a")+`
ORDER BY LOWER(TRIM(json_extract(a.data, '$.data.md5'))), parent, key`)
}

// groupDuplicateAttachmentBytes groups admitted rows by MD5 and keeps groups
// of two or more. Rows must arrive ordered by md5, then parent. A group is same_parent
// when every copy hangs off one parent, cross_parent otherwise. Equal MD5 is
// candidate evidence of equal bytes, not proof. reclaimable_bytes is the size
// of every copy beyond the first, emitted only when a member's size is known;
// each attachment belongs to exactly one group, so no byte counts twice.
func groupDuplicateAttachmentBytes(rows []map[string]any, admit func(parent string) bool) []map[string]any {
	groups := make([]map[string]any, 0)
	flush := func(md5 string, members []map[string]any) {
		if len(members) < 2 {
			return
		}
		parents := make([]string, 0, len(members))
		size := 0
		standalone := false
		attachments := make([]map[string]any, 0, len(members))
		for _, m := range members {
			parent := sqlStringValue(m["parent"])
			if parent == "" {
				standalone = true
			}
			if parent != "" && (len(parents) == 0 || parents[len(parents)-1] != parent) {
				parents = append(parents, parent)
			}
			att := map[string]any{
				"key":          sqlStringValue(m["key"]),
				"parent":       parent,
				"parent_title": sqlStringValue(m["parent_title"]),
				"filename":     sqlStringValue(m["filename"]),
				"link_mode":    sqlStringValue(m["link_mode"]),
			}
			if n := sqlIntValue(m["size"]); n > 0 {
				att["size_bytes"] = n
				if size == 0 {
					size = n
				}
			}
			attachments = append(attachments, att)
		}
		class := "cross_parent"
		if len(parents) == 1 && !standalone {
			class = "same_parent"
		}
		group := map[string]any{
			"md5":         md5,
			"class":       class,
			"count":       len(members),
			"parents":     parents,
			"attachments": attachments,
		}
		if size > 0 {
			group["size_bytes"] = size
			group["reclaimable_bytes"] = size * (len(members) - 1)
		}
		groups = append(groups, group)
	}
	var current string
	var members []map[string]any
	for _, r := range rows {
		if !admit(sqlStringValue(r["parent"])) {
			continue
		}
		md5 := strings.ToLower(strings.TrimSpace(sqlStringValue(r["md5"])))
		if md5 != current {
			flush(current, members)
			current, members = md5, nil
		}
		members = append(members, r)
	}
	flush(current, members)
	return groups
}

// duplicateAttachmentBytesFinding renders one MD5 group. The finding names no
// single item; Evidence.keys carries the parents so a scoped health run keeps
// it, and group/value give it a stable baseline identity.
func duplicateAttachmentBytesFinding(group map[string]any, src FindingSource) Finding {
	parents, _ := group["parents"].([]string)
	ev := map[string]any{
		"group":       "md5",
		"value":       group["md5"],
		"class":       group["class"],
		"count":       group["count"],
		"keys":        parents,
		"attachments": group["attachments"],
	}
	if v, ok := group["reclaimable_bytes"]; ok {
		ev["size_bytes"] = group["size_bytes"]
		ev["reclaimable_bytes"] = v
	}
	text := "Matching MD5 values are candidate evidence of identical files, not proof. Open the attachments in Zotero and compare them; delete a copy only after review. zotio never deletes attachments by hash."
	if group["class"] == "cross_parent" {
		text = "The same stored file is attached to more than one item, which can mean the items are duplicates. Review them with `zotio items duplicates`; merge or delete only after review. zotio never deletes attachments by hash."
	}
	return Finding{
		Kind:              duplicateAttachmentBytesKind,
		Severity:          sevInfo,
		Title:             fmt.Sprintf("%v stored attachments share MD5 %v", group["count"], group["md5"]),
		Evidence:          ev,
		Source:            src,
		RecommendedAction: &RecommendedAction{Text: text},
	}
}

// queryNonportablePDFAttachments lists PDF children stored as linked_file.
// Their bytes stay on the machine that linked them: Zotero sync and group
// members see only the path. imported_file and imported_url children are
// stored and travel; linked_url children are web links, not PDF files.
func queryNonportablePDFAttachments(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
	return db.QueryRawContext(ctx, `
SELECT
	a.id AS key,
	a.parent_key AS parent,
	COALESCE(json_extract(p.data, '$.data.title'), '') AS title,
	COALESCE(json_extract(a.data, '$.data.filename'), json_extract(a.data, '$.data.title'), '') AS name,
	COALESCE(json_extract(a.data, '$.data.path'), '') AS path
FROM resources a
LEFT JOIN resources p ON p.resource_type = 'items' AND p.id = a.parent_key
WHERE a.resource_type = 'items'
	AND a.item_type = 'attachment'
	AND COALESCE(a.parent_key, '') <> ''
	AND json_extract(a.data, '$.data.contentType') = 'application/pdf'
	AND json_extract(a.data, '$.data.linkMode') = 'linked_file'
	AND `+store.ItemNotTrashedSQL("a")+`
ORDER BY a.parent_key, a.id`)
}
