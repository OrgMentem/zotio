// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"zotio/internal/cli"
	"zotio/internal/mcp/bound"
	"zotio/internal/mcp/cobratree"
	"zotio/internal/store"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const mcpSearchMaxResults = 100

type nativeLibrary struct{ cli.MCPLibrary }

// RegisterTools registers the MCP framework tools plus the selected Cobra command surface.
func RegisterTools(s *server.MCPServer, library cli.MCPLibrary) {
	native := nativeLibrary{library}
	cli.ServeMCPLibrary(library)
	s.AddTool(
		mcplib.NewTool("search",
			mcplib.WithDescription("Full-text search across synced data. Set fulltext to resolve synced PDF-text hits to parent items. Requires sync first. Large responses are bounded to the MCP tool-result budget."),
			mcplib.WithString("query", mcplib.Required(), mcplib.Description("Search query (supports FTS5 syntax: AND, OR, NOT, quotes for phrases)")),
			mcplib.WithNumber("limit", mcplib.Description("Max results (default 25, maximum 100)"), mcplib.Min(1), mcplib.Max(mcpSearchMaxResults)),
			mcplib.WithBoolean("fulltext", mcplib.Description("Search only synced PDF text and return parent item context")),
			mcplib.WithString("scope", mcplib.Description("Item cohort: library | collection:KEY | tag:NAME | item:KEY | query:TEXT | saved-search:KEY; join arms with AND to intersect them, e.g. collection:KEY AND tag:NAME; requires fulltext. Membership applies before ranking and limit.")),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithDestructiveHintAnnotation(false),
		),
		native.handleSearch,
	)
	// SQL tool — ad-hoc analysis on synced data without API calls
	s.AddTool(
		mcplib.NewTool("sql",
			mcplib.WithDescription("Run read-only SQL against local database. Use for ad-hoc analysis, aggregations, and joins across synced resources. Requires sync first. Returns a JSON object with rows, truncated, and row_limit; large responses are bounded to the MCP tool-result budget."),
			mcplib.WithString("query", mcplib.Required(), mcplib.Description("SQL query (SELECT or WITH...SELECT). Every synced record is a row of resources (resource_type, id, data as JSON); for example SELECT json_extract(data, '$.data.title') FROM resources WHERE resource_type = 'items'. Read zotero://schema for the other tables.")),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithDestructiveHintAnnotation(false),
		),
		native.handleSQL,
	)

	// Context tool — front-loaded domain knowledge for agents.
	// Call this first to understand the API taxonomy, query patterns, and capabilities.
	s.AddTool(
		mcplib.NewTool("context",
			mcplib.WithDescription("Get API domain context: resource taxonomy, auth requirements, query tips, and unique capabilities. Call this first."),
			mcplib.WithReadOnlyHintAnnotation(true),
			mcplib.WithDestructiveHintAnnotation(false),
		),
		handleContext,
	)

	// Command surface for the rest of the Cobra tree, except commands marked
	// mcp:hidden (for example workflow run). ZOTIO_MCP_SURFACE selects
	// the shape. Default "facade" collapses the command tree behind a
	// command_search + command_run pair (~93% fewer tokens at connect, all
	// commands reachable on demand). "mirror" registers one lean MCP tool per
	// command (global flags stripped). Both run in-process against a fresh tree
	// and share the arg-safety guard.
	if mirrorSurface() {
		cobratree.RegisterAll(s, cli.RootCmd)
	} else {
		cobratree.RegisterOrchestration(s, cli.RootCmd)
	}
	cobratree.RegisterWorkflowSubmit(s, cli.RootCmd)
}

// mirrorSurface reports whether ZOTIO_MCP_SURFACE selects one tool per command
// instead of the command_search/command_run facade.
func mirrorSurface() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ZOTIO_MCP_SURFACE")), "mirror")
}

func (l nativeLibrary) handleSearch(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()
	if err := cobratree.RefuseUnknownArguments("search", args, "query", "limit", "fulltext", "scope"); err != nil {
		return mcplib.NewToolResultError(err.Error()), nil
	}
	query, ok := args["query"].(string)
	if !ok || strings.TrimSpace(query) == "" {
		return mcplib.NewToolResultError("query is required"), nil
	}

	limit := 25
	if rawLimit, exists := args["limit"]; exists {
		v, ok := rawLimit.(float64)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 1 || v > mcpSearchMaxResults {
			return mcplib.NewToolResultError(fmt.Sprintf("limit must be an integer from 1 through %d", mcpSearchMaxResults)), nil
		}
		limit = int(v)
	}

	fulltext, ok := args["fulltext"].(bool)
	if !ok && args["fulltext"] != nil {
		return mcplib.NewToolResultError("fulltext must be a boolean"), nil
	}
	var scope string
	if rawScope, exists := args["scope"]; exists {
		var ok bool
		scope, ok = rawScope.(string)
		if !ok {
			return mcplib.NewToolResultError("scope must be a string"), nil
		}
		scope = strings.TrimSpace(scope)
	}
	if scope != "" && !fulltext {
		return mcplib.NewToolResultError("scope requires fulltext: only full-text search resolves every hit to an item"), nil
	}

	db, err := store.OpenReadOnlyContext(ctx, l.DBPath())
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("opening database: %v", err)), nil
	}
	defer db.Close()

	var results []json.RawMessage
	if fulltext {
		parentKeys, scopeErr := l.ResolveFulltextSearchScope(ctx, db, scope)
		if scopeErr != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("resolving search scope: %v", scopeErr)), nil
		}
		var matches []store.FulltextSearchResult
		if parentKeys == nil || len(parentKeys) > 0 {
			var searchErr error
			matches, searchErr = db.SearchFulltextContext(ctx, store.FulltextSearch{Query: query, Limit: limit, ParentKeys: parentKeys})
			if searchErr != nil {
				return mcplib.NewToolResultError(fmt.Sprintf("full-text search failed: %v", searchErr)), nil
			}
		}
		if len(matches) == 0 && (parentKeys == nil || len(parentKeys) > 0) {
			ready, readyErr := db.FulltextSearchReadyContext(ctx)
			if readyErr != nil {
				return mcplib.NewToolResultError(fmt.Sprintf("checking fulltext index readiness: %v", readyErr)), nil
			}
			if !ready {
				return mcplib.NewToolResultError("no synced full text to search: full text was never synced or indexed; run `zotio sync --fulltext` to index PDF text"), nil
			}
		}
		results = make([]json.RawMessage, 0, len(matches))
		for _, match := range matches {
			raw, marshalErr := json.Marshal(match)
			if marshalErr != nil {
				return mcplib.NewToolResultError(fmt.Sprintf("encoding full-text search result: %v", marshalErr)), nil
			}
			results = append(results, raw)
		}
	} else {
		results, err = db.SearchContext(ctx, query, limit)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
		}
	}
	if len(results) == 0 {
		// Zero hits in a mirror without the library say nothing about it, and
		// neither does an empty scope: its members may not be mirrored yet.
		ready, readyErr := cli.ItemsMirrorReady(ctx, db)
		if readyErr != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("checking the items mirror: %v", readyErr)), nil
		}
		if !ready {
			return mcplib.NewToolResultError("no match, but the items mirror has no completed sync pass, so this does not show that the library lacks it; run `zotio sync`, then search again"), nil
		}
	}

	framed, err := bound.LibraryJSON(results)
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("encoding search results: %v", err)), nil
	}
	return mcplib.NewToolResultText(framed), nil
}

// validateReadOnlyQuery gates the MCP sql tool. The agent contract advertised
// to the host is ReadOnlyHintAnnotation(true); a false annotation on a
// mutating tool lets MCP hosts auto-approve writes and is treated as a real
// bug per the project's agent-native security model.
//
// The gate is an allowlist (SELECT or WITH only) applied AFTER stripping the
// leading whitespace, line comments, block comments, and semicolons that
// SQLite itself ignores before parsing. A naive HasPrefix check on a
// keyword blocklist is bypassable by prefixing the dangerous statement with
// "/* x */" or "-- x\n" — TrimSpace strips outer whitespace but does not
// understand SQL comment syntax. Combined with the empirical fact that
// modernc.org/sqlite's mode=ro does NOT block VACUUM INTO (writes a snapshot
// to a new file) or ATTACH DATABASE (opens a separate writable handle),
// such a bypass produces silent exfiltration to an attacker-chosen path.
//
// SELECT and WITH are the only allowed leading keywords. WITH supports
// SELECT-form CTEs; CTE-wrapped writes ("WITH x AS (...) INSERT ...") are
// caught by OpenReadOnly's mode=ro one layer down. PRAGMA, ATTACH, VACUUM,
// and every other DDL/DML keyword fail at this gate before reaching SQLite.
func validateReadOnlyQuery(query string) error {
	trimmed := stripLeadingSQLNoise(query)
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") {
		return fmt.Errorf("only SELECT queries are allowed")
	}
	if hasAdditionalSQLStatement(trimmed) {
		// modernc.org/sqlite executes semicolon-stacked statements in one Query
		// call, so a SELECT prefix is
		// insufficient. Allow one SELECT/WITH statement with trailing comments
		// or separators only; reject any second executable statement.
		return fmt.Errorf("only a single SELECT statement is allowed")
	}
	return nil
}

// hasAdditionalSQLStatement reports whether a second executable statement
// follows the first. It mirrors SQLite's tokenizer for every form that can
// hide a semicolon or a quote character: '...' strings, "..." and `...`
// identifiers (a doubled delimiter escapes), [...] identifiers (no escape;
// the first ] closes), and -- and /* */ comments. A form missing here lets a
// quote inside it desynchronise the scan, so `SELECT 1 AS [']; VACUUM INTO
// '/tmp/x'` would look like one statement while SQLite runs both.
func hasAdditionalSQLStatement(query string) bool {
	// quote is the closing delimiter of the quoted form being scanned; zero
	// outside one. Brackets close with ']' and cannot escape it.
	var quote byte
	inLineComment := false
	inBlockComment := false
	for i := 0; i < len(query); i++ {
		c := query[i]
		next := byte(0)
		if i+1 < len(query) {
			next = query[i+1]
		}
		switch {
		case inLineComment:
			if c == '\n' {
				inLineComment = false
			}
		case inBlockComment:
			if c == '*' && next == '/' {
				inBlockComment = false
				i++
			}
		case quote != 0:
			if c == quote {
				if quote != ']' && next == quote {
					i++
				} else {
					quote = 0
				}
			}
		default:
			switch {
			case c == '-' && next == '-':
				inLineComment = true
				i++
			case c == '/' && next == '*':
				inBlockComment = true
				i++
			case c == '\'' || c == '"' || c == '`':
				quote = c
			case c == '[':
				quote = ']'
			case c == ';':
				return stripLeadingSQLNoise(query[i+1:]) != ""
			}
		}
	}
	return false
}

// stripLeadingSQLNoise removes leading whitespace, SQL line comments
// (-- to end of line), block comments (/* ... */), and statement
// separators (;) from query. SQLite skips these before parsing the first
// keyword, so a security gate that does not strip them mismatches what the
// driver actually executes.
func stripLeadingSQLNoise(query string) string {
	for {
		query = strings.TrimLeft(query, " \t\r\n;")
		switch {
		case strings.HasPrefix(query, "--"):
			if idx := strings.IndexByte(query, '\n'); idx >= 0 {
				query = query[idx+1:]
				continue
			}
			return ""
		case strings.HasPrefix(query, "/*"):
			if idx := strings.Index(query[2:], "*/"); idx >= 0 {
				query = query[2+idx+2:]
				continue
			}
			return ""
		default:
			return query
		}
	}
}

const (
	sqlQueryTimeout = 15 * time.Second
	sqlRowLimit     = 5000
)

type sqlResultEnvelope struct {
	Rows      []map[string]any `json:"rows"`
	Truncated bool             `json:"truncated"`
	RowLimit  int              `json:"row_limit"`
}

func (l nativeLibrary) handleSQL(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()
	if err := cobratree.RefuseUnknownArguments("sql", args, "query"); err != nil {
		return mcplib.NewToolResultError(err.Error()), nil
	}
	query, ok := args["query"].(string)
	if !ok || query == "" {
		return mcplib.NewToolResultError("query is required"), nil
	}

	if err := validateReadOnlyQuery(query); err != nil {
		return mcplib.NewToolResultError(err.Error()), nil
	}

	db, err := store.OpenReadOnlyContext(ctx, l.DBPath())
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("opening database: %v", err)), nil
	}
	defer db.Close()

	queryCtx, cancel := context.WithTimeout(ctx, sqlQueryTimeout)
	defer cancel()

	rows, err := db.QueryContext(queryCtx, query)
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("query failed: %v", err)), nil
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("reading result columns: %v", err)), nil
	}
	// Rows are objects keyed by column name, so a repeated name would drop all
	// but its last value.
	seen := make(map[string]struct{}, len(cols))
	for _, col := range cols {
		if _, repeated := seen[col]; repeated {
			return mcplib.NewToolResultError(fmt.Sprintf("query returns more than one column named %q; give each its own name with AS", col)), nil
		}
		seen[col] = struct{}{}
	}
	results := make([]map[string]any, 0)
	truncated := false
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if len(results) >= sqlRowLimit {
			// The iterator keeps stepping past the row limit (see
			// TestHandleSQLSurfacesIteratorErrorAfterRowLimit) so rows.Err()
			// below still observes a failure SQLite raises on a later row;
			// breaking here would mask a broken query behind a successful
			// truncated envelope. Only Next() runs past the limit -- no Scan,
			// no allocation -- so the cost stays bounded by sqlQueryTimeout
			// rather than result-set size.
			truncated = true
			continue
		}
		if err := rows.Scan(ptrs...); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("scanning row: %v", err)), nil
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = normalizeSQLValue(values[i])
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("query failed: %v", err)), nil
	}

	payload := sqlResultEnvelope{
		Rows:      results,
		Truncated: truncated,
		RowLimit:  sqlRowLimit,
	}
	framed, err := bound.LibraryJSON(payload)
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("encoding query results: %v", err)), nil
	}
	return mcplib.NewToolResultText(framed), nil
}

func normalizeSQLValue(v any) any {
	switch x := v.(type) {
	case []byte:
		return string(x)
	default:
		return x
	}
}

func handleContext(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	if err := cobratree.RefuseUnknownArguments("context", req.GetArguments()); err != nil {
		return mcplib.NewToolResultError(err.Error()), nil
	}
	// Single source of truth shared with the zotero://context MCP resource
	// (see resources.go domainContext).
	data, err := json.MarshalIndent(domainContext(), "", "  ")
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("encoding context: %v", err)), nil
	}
	return mcplib.NewToolResultText(string(data)), nil
}
