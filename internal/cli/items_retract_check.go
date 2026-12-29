// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const maxRetractionProviderResponseBytes = 4 << 20

// crossrefRetractionBaseURL is overridable for retraction lookups.
var crossrefRetractionBaseURL = "https://api.crossref.org"

type retractionCheckFinding struct {
	ItemKey    string `json:"item_key"`
	Title      string `json:"title"`
	DOI        string `json:"doi"`
	Status     string `json:"status"`
	UpdateType string `json:"update_type"`
	Label      string `json:"label,omitempty"`
	NoticeDOI  string `json:"notice_doi,omitempty"`
	UpdateDate string `json:"update_date,omitempty"`
	Source     string `json:"source,omitempty"`
}

type retractionCheckError struct {
	ItemKey string `json:"item_key"`
	DOI     string `json:"doi"`
	Error   string `json:"error"`
}

type retractionCheckSummary struct {
	Checked      int `json:"checked"`
	Flagged      int `json:"flagged"`
	Unregistered int `json:"unregistered"`
	Errors       int `json:"errors,omitempty"`
}

type retractionCheckReport struct {
	Findings []retractionCheckFinding `json:"findings"`
	Summary  retractionCheckSummary   `json:"summary"`
	Errors   []retractionCheckError   `json:"errors,omitempty"`
}

type crossrefRetractionResponse struct {
	Status      string `json:"status"`
	MessageType string `json:"message-type"`
	Message     *struct {
		DOI       string                 `json:"DOI"`
		UpdatedBy []crossrefUpdateNotice `json:"updated-by"`
	} `json:"message"`
}

type crossrefUpdateNotice struct {
	DOI     string `json:"DOI"`
	Type    string `json:"type"`
	Label   string `json:"label"`
	Source  string `json:"source"`
	Updated struct {
		DateParts [][]int `json:"date-parts"`
	} `json:"updated"`
}

// newItemsRetractCheckCmd registers read-only DOI retraction checking under items.
func newItemsRetractCheckCmd(flags *rootFlags) *cobra.Command {
	var flagLimit int
	var flagCollection string
	var flagScope string

	cmd := &cobra.Command{
		Use:   "retract-check",
		Short: "Check DOI-bearing local items for CrossRef retraction notices",
		Long: `Check DOI-bearing items from the locally synced store against CrossRef's
updated-by metadata. The command reports retractions, expressions of concern,
and corrections without writing to Zotero. Run 'zotio sync' first so the local
store is current.`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if flagCollection != "" {
				if err := validateKeyArg("collection", flagCollection); err != nil {
					return err
				}
			}
			scopeExpr, err := collectionScopeExpr(flagScope, flagCollection)
			if err != nil {
				return err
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

			sel, err := resolveScopeSelection(cmd, flags, "items retract-check", db, scopeExpr)
			if err != nil {
				return err
			}
			report, err := runRetractionCheckCached(cmd.Context(), db, &http.Client{Timeout: enrichTimeout(flags.timeout)}, flagLimit, flagCollection, nil, sel.Keys)
			if err != nil {
				return err
			}
			if err := renderRetractionCheckReport(cmd, flags, report); err != nil {
				return err
			}
			if report.Summary.Errors > 0 {
				// The report above already lists every failed DOI in errors[], so
				// the central printer must not add a second JSON document.
				return markRendered(degradedErr(fmt.Errorf("items retract-check: %d CrossRef lookup(s) failed; results incomplete", report.Summary.Errors)))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Maximum DOI-bearing items to check (0 = no limit)")
	cmd.Flags().StringVar(&flagCollection, "collection", "", "Scope checks to items in a collection key (same as --scope collection:KEY)")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)

	return cmd
}

// queryRetractionCheckItems reuses the enrichment validation selector for DOI-bearing local items.
func queryRetractionCheckItems(ctx context.Context, db localQueryStore, limit int, collection string) ([]map[string]any, error) {
	return queryEnrichValidationItems(ctx, db, limit, collection)
}

// retractionLookupCache lets long-lived callers (watch) skip CrossRef lookups
// for DOIs they already resolved. Only successful lookups are stored, so a
// failed DOI is retried on the next scan. lastKnown answers from any earlier
// successful lookup, expired or not, so a failed refresh keeps its findings.
type retractionLookupCache interface {
	lookup(doi string) (notices []crossrefUpdateNotice, registered bool, ok bool)
	lastKnown(doi string) (notices []crossrefUpdateNotice, registered bool, ok bool)
	store(doi string, notices []crossrefUpdateNotice, registered bool)
}

// runRetractionCheckCached scans DOI-bearing rows while preserving the
// report-only exit contract, with an optional per-DOI
// cache; cache hits skip both the request and the pacing sleep. A non-nil
// keys set restricts the lookup to that cohort before any network request;
// nil means the whole library.
func runRetractionCheckCached(ctx context.Context, db localQueryStore, httpClient *http.Client, limit int, collection string, cache retractionLookupCache, keys map[string]bool) (retractionCheckReport, error) {
	queryLimit := limit
	if keys != nil {
		queryLimit = 0
	}
	rows, err := queryRetractionCheckItems(ctx, db, queryLimit, collection)
	if err != nil {
		return retractionCheckReport{}, fmt.Errorf("querying DOI-bearing items: %w", err)
	}
	if keys != nil {
		kept := rows[:0]
		for _, row := range rows {
			if keys[sqlStringValue(row["key"])] {
				kept = append(kept, row)
			}
		}
		rows = kept
		if limit > 0 && len(rows) > limit {
			rows = rows[:limit]
		}
	}

	return checkRetractionRows(ctx, rows, httpClient, cache)
}

// checkRetractionRows uses the same rows the caller selected for coverage.
func checkRetractionRows(ctx context.Context, rows []map[string]any, httpClient *http.Client, cache retractionLookupCache) (retractionCheckReport, error) {
	report := retractionCheckReport{Findings: []retractionCheckFinding{}}
	calls := 0
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		key := sqlStringValue(row["key"])
		title := sqlStringValue(row["title"])
		doi := normalizeDOI(sqlStringValue(row["doi"]))
		if doi == "" {
			continue
		}
		var notices []crossrefUpdateNotice
		var registered, cached bool
		if cache != nil {
			notices, registered, cached = cache.lookup(doi)
		}
		if !cached {
			if calls > 0 {
				if err := sleepWithContext(ctx, 200*time.Millisecond); err != nil {
					return report, err
				}
			}
			calls++
		}
		report.Summary.Checked++

		if !cached {
			var err error
			notices, registered, err = lookupCrossrefRetractionNotices(ctx, httpClient, doi)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return report, ctxErr
			}
			if err != nil {
				report.Errors = append(report.Errors, retractionCheckError{ItemKey: key, DOI: doi, Error: err.Error()})
				report.Summary.Errors = len(report.Errors)
				// A failed refresh must not read as "no longer retracted":
				// fall back to the last successful answer when there is one.
				var known bool
				if cache != nil {
					notices, registered, known = cache.lastKnown(doi)
				}
				if !known {
					continue
				}
			} else if cache != nil {
				cache.store(doi, notices, registered)
			}
		}
		if !registered {
			report.Summary.Unregistered++
			continue
		}
		first := len(report.Findings)
		for _, notice := range notices {
			report.Findings = append(report.Findings, retractionCheckFinding{
				ItemKey:    key,
				Title:      title,
				DOI:        doi,
				Status:     classifyCrossrefUpdateStatus(notice.Type),
				UpdateType: strings.TrimSpace(notice.Type),
				Label:      strings.TrimSpace(notice.Label),
				NoticeDOI:  normalizeDOI(notice.DOI),
				UpdateDate: crossrefDatePartsString(notice.Updated.DateParts),
				Source:     strings.TrimSpace(notice.Source),
			})
		}
		slices.SortFunc(report.Findings[first:], compareRetractionNotices)
	}
	report.Summary.Flagged = len(report.Findings)
	return report, nil
}

// compareRetractionNotices orders one item's notices most severe first, then
// newest first, so a consumer that keeps one notice per item gets the same,
// worst one whatever order CrossRef listed them in.
func compareRetractionNotices(a, b retractionCheckFinding) int {
	return cmp.Or(
		cmp.Compare(retractionNoticeRank(a), retractionNoticeRank(b)),
		cmp.Compare(b.UpdateDate, a.UpdateDate),
		cmp.Compare(a.NoticeDOI, b.NoticeDOI),
		cmp.Compare(a.UpdateType, b.UpdateType),
	)
}

func retractionNoticeRank(f retractionCheckFinding) int {
	switch {
	case f.Status == "retracted":
		return 0
	case strings.EqualFold(f.UpdateType, "partial_retraction"):
		return 1
	case f.Status == "concern":
		return 2
	default:
		return 3
	}
}

// lookupCrossrefRetractionNotices makes CrossRef DOI lookups context-aware, capped, and testable by base URL.
func lookupCrossrefRetractionNotices(ctx context.Context, httpClient *http.Client, doi string) ([]crossrefUpdateNotice, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, crossrefRetractionWorksURL(doi), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", crossrefContentType)
	req.Header.Set("User-Agent", crossrefUserAgent)

	resp, err := sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("querying CrossRef for DOI %s: %w", doi, err)
	}
	defer resp.Body.Close()
	body, err := readCappedExternalBody(resp.Body, maxRetractionProviderResponseBytes)
	if err != nil {
		return nil, false, fmt.Errorf("reading CrossRef response for DOI %s: %w", doi, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("CrossRef lookup for DOI %s returned HTTP %d: %s", doi, resp.StatusCode, preprintProviderBody(body))
	}

	var decoded crossrefRetractionResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, false, fmt.Errorf("parsing CrossRef response for DOI %s: %w", doi, err)
	}
	// A work may omit updated-by, but not its DOI. An alias can return
	// the primary DOI, so the identifier need not equal the query.
	if decoded.Message == nil || strings.TrimSpace(decoded.Message.DOI) == "" ||
		(decoded.Status != "" && decoded.Status != "ok") || (decoded.MessageType != "" && decoded.MessageType != "work") {
		return nil, false, fmt.Errorf("CrossRef returned no work for DOI %s", doi)
	}
	notices := slices.DeleteFunc(decoded.Message.UpdatedBy, func(n crossrefUpdateNotice) bool { return strings.TrimSpace(n.Type) == "" })
	return notices, true, nil
}

// probeCrossrefRetractionAPI probes CrossRef separately so health skips loudly on network preconditions.
func probeCrossrefRetractionAPI(ctx context.Context, httpClient *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(crossrefRetractionBaseURL, "/")+"/works?rows=0", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", crossrefContentType)
	req.Header.Set("User-Agent", crossrefUserAgent)
	resp, err := sameOriginExternalFetchHTTPClient(httpClient, false).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readCappedExternalBody(resp.Body, maxRetractionProviderResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// crossrefRetractionWorksURL builds CrossRef work URLs from the overridable base.
func crossrefRetractionWorksURL(doi string) string {
	return strings.TrimRight(crossrefRetractionBaseURL, "/") + "/works/" + url.PathEscape(doi)
}

// classifyCrossrefUpdateStatus collapses CrossRef update types into user-facing statuses.
func classifyCrossrefUpdateStatus(updateType string) string {
	lower := strings.ToLower(strings.TrimSpace(updateType))
	switch {
	case lower == "retraction" || lower == "withdrawal" || lower == "removal":
		return "retracted"
	case lower == "partial_retraction" || strings.Contains(lower, "concern"):
		return "concern"
	default:
		return "correction"
	}
}

// crossrefDatePartsString renders CrossRef date-parts without inventing missing precision.
func crossrefDatePartsString(parts [][]int) string {
	if len(parts) == 0 || len(parts[0]) == 0 {
		return ""
	}
	date := parts[0]
	switch len(date) {
	case 1:
		return fmt.Sprintf("%04d", date[0])
	case 2:
		return fmt.Sprintf("%04d-%02d", date[0], date[1])
	default:
		return fmt.Sprintf("%04d-%02d-%02d", date[0], date[1], date[2])
	}
}

// sleepWithContext keeps the mandated CrossRef pacing cancellable.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// renderRetractionCheckReport renders table output for humans and JSON for machine modes.
func renderRetractionCheckReport(cmd *cobra.Command, flags *rootFlags, report retractionCheckReport) error {
	if wantsHumanTable(cmd.OutOrStdout(), flags) {
		if len(report.Findings) > 0 {
			rows := make([][]string, 0, len(report.Findings))
			for _, f := range report.Findings {
				rows = append(rows, []string{f.ItemKey, f.Status, f.UpdateType, f.NoticeDOI, f.UpdateDate, f.Source, f.Title})
			}
			if err := flags.printTable(cmd, []string{"KEY", "STATUS", "TYPE", "NOTICE DOI", "DATE", "SOURCE", "TITLE"}, rows); err != nil {
				return err
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Checked %d DOI-bearing items; %d update notices flagged; %d DOI(s) not registered with CrossRef.\n", report.Summary.Checked, report.Summary.Flagged, report.Summary.Unregistered)
		if report.Summary.Errors > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "%d CrossRef lookup error(s) were recorded; rerun with --json for details.\n", report.Summary.Errors)
		}
		return nil
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
}
