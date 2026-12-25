// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// tagAuditPrefer selects the canonical spelling within a duplicate tag group.
// "frequency" (the default, and the only policy in effect before --prefer
// existed) picks whichever spelling carries the most items; the case
// policies instead rewrite the group's normalized name into a single
// consistent convention. See buildTagAuditPlans for the automatic-tag
// carve-out that keeps a case policy from mangling MeSH-style imports.
type tagAuditPrefer string

const (
	tagAuditPreferFrequency tagAuditPrefer = "frequency"
	tagAuditPreferSentence  tagAuditPrefer = "sentence"
	tagAuditPreferTitle     tagAuditPrefer = "title"
	tagAuditPreferLower     tagAuditPrefer = "lower"
)

func parseTagAuditPrefer(value string) (tagAuditPrefer, error) {
	switch tagAuditPrefer(value) {
	case tagAuditPreferFrequency, tagAuditPreferSentence, tagAuditPreferTitle, tagAuditPreferLower:
		return tagAuditPrefer(value), nil
	default:
		return "", usageErr(fmt.Errorf("invalid --prefer %q: want one of frequency, sentence, title, lower", value))
	}
}

type tagAuditPlan struct {
	Canonical      string   `json:"canonical"`
	Aliases        []string `json:"aliases"`
	TotalItems     int      `json:"total_items"`
	RenameCommands []string `json:"rename_commands"`
	// AutomaticSkipped is true when a non-frequency --prefer policy could not
	// be applied to this group because at least one of its variants carries
	// Zotero's automatic tag type (type: 1) on some item -- e.g. a
	// MeSH-derived term imported by a translator, where the library's Title
	// Case is already correct and a blanket case rewrite would mangle it.
	// The group falls back to the frequency policy instead, and this flag
	// surfaces that so the caller doesn't silently disagree with --prefer.
	AutomaticSkipped bool `json:"automatic_skipped,omitempty"`
}

type countedTag struct {
	name  string
	count int
}

// tagAuditResult is one read of the tag-drift plane: the plan a user reads,
// and the same drift restated as findings. Both come from one store open, so
// the plan and the findings can never disagree about what drifted.
type tagAuditResult struct {
	TotalTags int
	Plans     []tagAuditPlan
	Findings  []Finding
	Prov      DataProvenance
}

func newTagsAuditCmd(flags *rootFlags) *cobra.Command {
	var prefer string
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Audit tags for case and spacing drift",
		Example: `  zotio tags audit
  zotio tags audit --json
  zotio tags audit --prefer title`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			policy, err := parseTagAuditPrefer(prefer)
			if err != nil {
				return err
			}
			res, err := readTagAudit(cmd, flags, policy)
			if err != nil {
				return err
			}
			if flags.quiet {
				return nil
			}
			if !wantsHumanTable(cmd.OutOrStdout(), flags) {
				data, err := json.Marshal(res.Plans)
				if err != nil {
					return err
				}
				data, err = applyFieldFlags(json.RawMessage(data), flags)
				if err != nil {
					return err
				}
				wrapped, err := wrapWithProvenance(data, res.Prov)
				if err != nil {
					return err
				}
				wrapped, err = tagAuditEnvelopeWithFindings(wrapped, res.Findings)
				if err != nil {
					return err
				}
				return printOutput(cmd.OutOrStdout(), wrapped, true)
			}
			return printTagAuditReport(cmd, flags, res.TotalTags, res.Plans, policy)
		},
	}
	cmd.Flags().StringVar(&prefer, "prefer", string(tagAuditPreferFrequency),
		"Canonical spelling policy for duplicate groups: frequency (default, most-used spelling wins), sentence, title, or lower. Automatic (type 1) tags always keep the frequency canonical to avoid mangling MeSH-style imports.")
	cmd.AddCommand(newTagsAuditFixCmd(flags))
	return cmd
}

func newTagsAuditFixCmd(flags *rootFlags) *cobra.Command {
	var prefer string
	var keysFrom string
	cmd := &cobra.Command{
		Use:   "fix",
		Short: "Apply the tag rename plan produced by tags audit",
		Example: `  zotio tags audit fix --yes
  zotio tags audit fix --prefer title --yes
  zotio tags audit --json | zotio tags audit fix --keys-from - --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			policy, err := parseTagAuditPrefer(prefer)
			if err != nil {
				return err
			}
			// Resolve the key filter before opening the store so a malformed
			// pipe fails before any read work.
			var keyFilter map[string]bool
			if cmd.Flags().Changed("keys-from") {
				if strings.TrimSpace(keysFrom) == "" {
					// An unset shell variable must not widen the fix to the
					// whole library.
					return usageErr(fmt.Errorf("--keys-from needs a file or '-' for stdin; got an empty value"))
				}
				keys, err := resolveKeys(commandContext(cmd), nil, keysFrom, cmd.InOrStdin())
				if err != nil {
					return err
				}
				keyFilter = make(map[string]bool, len(keys))
				for _, key := range keys {
					if err := validateKeyArg("item", key); err != nil {
						return err
					}
					keyFilter[key] = true
				}
			}
			res, err := readTagAudit(cmd, flags, policy)
			if err != nil {
				return err
			}
			var renameApply func(tagRenameUpdate) (string, any, error)
			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			if rawDB == nil {
				return preconditionErr(fmt.Errorf("no local data. Run '%s' first", libraryScopedCommand(flags, "zotio sync")))
			}
			defer rawDB.Close()
			ops, err := buildTagAuditFixOps(localQueryStore{rawDB}, res.Plans, func(update tagRenameUpdate) (string, any, error) {
				if renameApply == nil {
					err := fmt.Errorf("write client not initialized")
					return "failed", err.Error(), err
				}
				return renameApply(update)
			})
			if err != nil {
				return err
			}
			// --max-changes counts what will actually be written, so narrow the
			// plan before the mutation engine sees it.
			if keyFilter != nil {
				ops = filterTagAuditFixOps(ops, keyFilter)
			}

			if resolveMutationMode(flags).Apply && len(ops) > 0 {
				c, err := flags.newWriteClient()
				if err != nil {
					return err
				}
				renameApply = func(update tagRenameUpdate) (string, any, error) {
					return applyTagRenameUpdate(c, update)
				}
			}

			env, runErr := runMutation(cmd.Context(), flags, "tags.audit.fix", ops)
			return renderMutationResult(cmd, flags, env, runErr, func(env mutation.Envelope) string {
				if line, ok := oneOpOutcome(env); ok {
					return line
				}
				action := "would fix"
				if env.Mode == "apply" {
					action = "fixed"
				}
				return fmt.Sprintf("%s %d tag item write(s)", action, env.Plan.Summary.Planned)
			})
		},
	}
	cmd.Flags().StringVar(&prefer, "prefer", string(tagAuditPreferFrequency),
		"Canonical spelling policy for duplicate groups: frequency, sentence, title, or lower. Must match the --prefer used for `tags audit` to apply the same targets shown there.")
	cmd.Flags().StringVar(&keysFrom, "keys-from", "",
		"Read item keys from a file or '-' for stdin (the `tags audit --json` finding envelope is accepted directly), then rename tags only on those items")
	return cmd
}

// tagAuditDistinctQuery and tagAuditCountQuery enumerate library tags and the
// items carrying each (one row per tag and item, so a drift group can count
// its items once however many of its spellings they carry). They are shared by
// `tags audit` and the `library health` tag-drift check so the two never drift.
var tagAuditDistinctQuery = `
SELECT DISTINCT json_extract(tags.value, '$.tag') AS tag_name
FROM resources, json_each(json_extract(data, '$.data.tags')) AS tags
WHERE resource_type = 'items' AND tag_name IS NOT NULL AND tag_name != ''
	AND ` + store.ItemNotTrashedSQL("resources")

var tagAuditCountQuery = `
SELECT DISTINCT json_extract(tags.value, '$.tag') AS tag_name, resources.id AS item_key
FROM resources, json_each(json_extract(data, '$.data.tags')) AS tags
WHERE resource_type = 'items' AND tag_name IS NOT NULL AND tag_name != ''
	AND ` + store.ItemNotTrashedSQL("resources")

// tagAuditAutomaticQuery names every distinct tag that carries Zotero's
// automatic type (type: 1) on at least one item. A non-frequency --prefer
// policy skips any duplicate group containing one of these names: automatic
// tags are typically translator/MeSH imports where the source casing (often
// Title Case) is the correct one, and a blanket case rewrite would corrupt
// it. See buildTagAuditPlans.
var tagAuditAutomaticQuery = `
SELECT DISTINCT json_extract(tags.value, '$.tag') AS tag_name
FROM resources, json_each(json_extract(data, '$.data.tags')) AS tags
WHERE resource_type = 'items' AND tag_name IS NOT NULL AND tag_name != ''
	AND CAST(json_extract(tags.value, '$.type') AS INTEGER) = 1
	AND ` + store.ItemNotTrashedSQL("resources")

// tagAuditDriftItemKeysQuery names every item carrying one of the drifted
// spellings. It deliberately applies no item-type filter, matching
// tagAuditAliasItemsQuery: `tags audit fix` renames the alias on every item
// that carries it, attachments and notes included, so a finding that named a
// narrower set would promise a fix the fixer does not perform.
var tagAuditDriftItemKeysQuery = `
SELECT DISTINCT json_extract(tags.value, '$.tag') AS tag_name, r.id AS item_key
FROM resources r, json_each(json_extract(r.data, '$.data.tags')) AS tags
WHERE r.resource_type = 'items' AND tag_name IN (%s)
	AND ` + store.ItemNotTrashedSQL("r") + `
ORDER BY r.id ASC`

// readTagAudit reads the audit from the local store. A missing store is a
// precondition failure (exit 9).
func readTagAudit(cmd *cobra.Command, flags *rootFlags, prefer tagAuditPrefer) (tagAuditResult, error) {
	rawDB, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return tagAuditResult{}, fmt.Errorf("opening database: %w", err)
	}
	if rawDB == nil {
		return tagAuditResult{}, errUnsyncedStoreFor(cmd, flags)
	}
	defer rawDB.Close()
	prov := localProvenance(rawDB, "tags", "local_only")
	db := localQueryStore{rawDB}

	tagRows, err := db.QueryRaw(tagAuditDistinctQuery)
	if err != nil {
		return tagAuditResult{}, fmt.Errorf("querying tags: %w", err)
	}
	countRows, err := db.QueryRaw(tagAuditCountQuery)
	if err != nil {
		return tagAuditResult{}, fmt.Errorf("querying tag counts: %w", err)
	}
	automaticTags := map[string]bool{}
	if prefer != tagAuditPreferFrequency {
		automaticRows, err := db.QueryRaw(tagAuditAutomaticQuery)
		if err != nil {
			return tagAuditResult{}, fmt.Errorf("querying automatic tags: %w", err)
		}
		for _, row := range automaticRows {
			if name := sqlStringValue(row["tag_name"]); name != "" {
				automaticTags[name] = true
			}
		}
	}

	plans := buildTagAuditPlansFor(flags.group, tagRows, countRows, prefer, automaticTags)
	findings, err := tagAuditFindings(db, plans, FindingSource{Kind: prov.Source, SyncedAt: prov.SyncedAt})
	if err != nil {
		return tagAuditResult{}, fmt.Errorf("querying drifted tag items: %w", err)
	}
	scopeFindingCommands(flags, findings)
	return tagAuditResult{TotalTags: len(tagRows), Plans: plans, Findings: findings, Prov: prov}, nil
}

// scopeFindingCommands renders the findings' commands for the library the run
// read, so a group-scoped run never suggests the personal library. Findings can
// share an action, so each gets its own copy.
func scopeFindingCommands(flags *rootFlags, findings []Finding) {
	if flags == nil || flags.group == "" {
		return
	}
	for i := range findings {
		if action := findings[i].RecommendedAction; action != nil && action.Command != "" {
			findings[i].RecommendedAction = &RecommendedAction{Command: libraryScopedCommand(flags, action.Command), Text: action.Text}
		}
	}
}

// tagAuditFindings restates the merge plan as the shared finding envelope,
// one finding per (drifted spelling, item) pair. `library health` reports the
// same condition grouped by canonical name; this command fans it out per item
// exactly as `items duplicates` does against `library health`'s grouped
// duplicate_candidates, because a per-item finding is what carries the
// (kind, item_key) identity and what `--keys-from` can pipe into the fixer.
// The kind, severity and recommended action are the ones runTagDrift emits;
// one condition must not grow two vocabularies.
func tagAuditFindings(db localQueryStore, plans []tagAuditPlan, source FindingSource) ([]Finding, error) {
	aliases := make([]any, 0, len(plans))
	for _, plan := range plans {
		for _, alias := range plan.Aliases {
			aliases = append(aliases, alias)
		}
	}
	if len(aliases) == 0 {
		return []Finding{}, nil
	}
	rows, err := db.QueryRaw(fmt.Sprintf(tagAuditDriftItemKeysQuery, placeholders(len(aliases))), aliases...)
	if err != nil {
		return nil, err
	}
	keysByAlias := make(map[string][]string, len(aliases))
	for _, row := range rows {
		alias := sqlStringValue(row["tag_name"])
		key := sqlStringValue(row["item_key"])
		if alias == "" || key == "" {
			continue
		}
		keysByAlias[alias] = append(keysByAlias[alias], key)
	}

	findings := make([]Finding, 0, len(rows))
	for _, plan := range plans {
		for _, alias := range plan.Aliases {
			// One evidence map per alias, shared by that alias's items: the
			// group-level facts are identical for all of them.
			evidence := map[string]any{
				"canonical":   plan.Canonical,
				"aliases":     plan.Aliases,
				"total_items": plan.TotalItems,
				"tag":         alias,
			}
			for _, key := range keysByAlias[alias] {
				findings = append(findings, Finding{
					Kind:              "tag_drift",
					Severity:          sevHigh,
					ItemKey:           key,
					Evidence:          evidence,
					Source:            source,
					Autofixable:       true,
					RecommendedAction: &RecommendedAction{Command: "zotio tags audit fix"},
				})
			}
		}
	}
	return findings, nil
}

// tagAuditEnvelopeWithFindings puts the finding envelope beside .results
// instead of replacing it. `tags audit` is a list read whose .results array
// holds the merge plan (walktest N-1 wrapped it for exactly that reason, and
// RenameCommands inside it is the manual escape hatch users copy), while
// --keys-from reads a top-level `findings` key (addJSONObjectKeys). Both keys
// therefore ship: the plan stays the user-facing output, the findings carry
// the pipeable identity. Findings are never passed through --select, whose
// field paths name plan fields; stripping item_key out of them would silently
// break the pipe.
func tagAuditEnvelopeWithFindings(wrapped json.RawMessage, findings []Finding) (json.RawMessage, error) {
	envelope := map[string]json.RawMessage{}
	if err := json.Unmarshal(wrapped, &envelope); err != nil {
		return nil, err
	}
	data, err := json.Marshal(findings)
	if err != nil {
		return nil, err
	}
	envelope["findings"] = data
	return json.Marshal(envelope)
}

// filterTagAuditFixOps narrows the library-wide plan to the items --keys-from
// named. `tags audit fix` otherwise has no item selector at all, so the pipe
// is also the only way to bound its blast radius.
func filterTagAuditFixOps(ops []mutation.Op, keys map[string]bool) []mutation.Op {
	kept := ops[:0]
	for _, op := range ops {
		if keys[op.Key] {
			kept = append(kept, op)
		}
	}
	return kept
}

// tagAuditAliasItemsQuery reads the items that carry any alias of the bound JSON
// array: one scan of the mirror, however many aliases the plan has.
var tagAuditAliasItemsQuery = `
SELECT data
FROM resources r
WHERE r.resource_type = 'items'
	AND EXISTS (
		SELECT 1
		FROM json_each(json_extract(r.data, '$.data.tags')) AS tags
		WHERE json_extract(tags.value, '$.tag') IN (SELECT value FROM json_each(?))
	)
	AND ` + store.ItemNotTrashedSQL("r") + `
ORDER BY r.id ASC`

func buildTagAuditFixOps(db localQueryStore, plans []tagAuditPlan, apply func(tagRenameUpdate) (string, any, error)) ([]mutation.Op, error) {
	carriers, err := tagAuditAliasCarriers(db, plans)
	if err != nil {
		return nil, fmt.Errorf("planning tag audit fix: %w", err)
	}
	ops := make([]mutation.Op, 0)
	for _, plan := range plans {
		canonical := plan.Canonical
		for _, alias := range plan.Aliases {
			data, err := json.Marshal(carriers[alias])
			if err != nil {
				return nil, err
			}
			updates, err := buildTagRenameUpdates(data, alias, canonical)
			if err != nil {
				return nil, fmt.Errorf("planning tag audit fix for %q: %w", alias, err)
			}
			for _, update := range updates {
				ops = append(ops, tagRenameOp("tags.audit.fix:"+alias+":"+update.key, update, alias, canonical, apply))
			}
		}
	}
	return ops, nil
}

// tagAuditAliasCarriers maps each alias to the items that carry it, in key order.
func tagAuditAliasCarriers(db localQueryStore, plans []tagAuditPlan) (map[string][]json.RawMessage, error) {
	carriers := map[string][]json.RawMessage{}
	aliases := []string{}
	for _, plan := range plans {
		for _, alias := range plan.Aliases {
			carriers[alias] = []json.RawMessage{}
			aliases = append(aliases, alias)
		}
	}
	encoded, err := json.Marshal(aliases)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryRaw(tagAuditAliasItemsQuery, string(encoded))
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		raw := json.RawMessage(sqlStringValue(row["data"]))
		var item struct {
			Data struct {
				Tags []struct {
					Tag string `json:"tag"`
				} `json:"tags"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("parsing mirrored item: %w", err)
		}
		seen := map[string]bool{}
		for _, tag := range item.Data.Tags {
			if items, isAlias := carriers[tag.Tag]; isAlias && !seen[tag.Tag] {
				seen[tag.Tag] = true
				carriers[tag.Tag] = append(items, raw)
			}
		}
	}
	return carriers, nil
}

func buildTagAuditPlans(tagRows, countRows []map[string]any, prefer tagAuditPrefer, automaticTags map[string]bool) []tagAuditPlan {
	return buildTagAuditPlansFor("", tagRows, countRows, prefer, automaticTags)
}

// buildTagAuditPlansFor builds the plans with rename commands for group's
// library ("" for the personal library).
func buildTagAuditPlansFor(group string, tagRows, countRows []map[string]any, prefer tagAuditPrefer, automaticTags map[string]bool) []tagAuditPlan {
	items := make(map[string][]string, len(tagRows))
	for _, row := range countRows {
		name := sqlStringValue(row["tag_name"])
		if name == "" {
			continue
		}
		items[name] = append(items[name], sqlStringValue(row["item_key"]))
	}

	groups := make(map[string][]countedTag)
	seen := make(map[string]bool, len(tagRows))
	for _, row := range tagRows {
		name := sqlStringValue(row["tag_name"])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		normalized := normalizeTagAuditName(name)
		if normalized == "" {
			continue
		}
		groups[normalized] = append(groups[normalized], countedTag{name: name, count: len(items[name])})
	}

	plans := make([]tagAuditPlan, 0)
	for normalized, tags := range groups {
		if len(tags) <= 1 {
			continue
		}
		sort.Slice(tags, func(i, j int) bool {
			if tags[i].count != tags[j].count {
				return tags[i].count > tags[j].count
			}
			return tags[i].name < tags[j].name
		})

		// Frequency is always the fallback: it is the only policy applied
		// when --prefer is left at its default, and it is also what a
		// non-frequency policy falls back to for a group carrying an
		// automatic (type 1) tag, so the plan never mangles a MeSH-style
		// import into some other case convention.
		effectivePrefer := prefer
		automaticSkipped := false
		if prefer != tagAuditPreferFrequency {
			for _, tag := range tags {
				if automaticTags[tag.name] {
					automaticSkipped = true
					effectivePrefer = tagAuditPreferFrequency
					break
				}
			}
		}

		canonical := tagAuditCanonicalName(effectivePrefer, normalized, tags)
		aliases := make([]string, 0, len(tags)-1)
		commands := make([]string, 0, len(tags))
		groupItems := map[string]bool{}
		for _, tag := range tags {
			for _, key := range items[tag.name] {
				groupItems[key] = true
			}
			if tag.name == canonical {
				continue
			}
			aliases = append(aliases, tag.name)
			if tagOrOperatorRE.MatchString(tag.name) {
				continue // tags rename cannot select it; tags audit fix can
			}
			// Single-quote generated shell arguments and render line breaks inert.
			commands = append(commands, renderFollowUpCommand(group, quoteTagAuditCommandArg,
				commandText("tags rename --from"), commandValue(tag.name),
				commandText("--to"), commandValue(canonical)))
		}
		plans = append(plans, tagAuditPlan{
			Canonical:        canonical,
			Aliases:          aliases,
			TotalItems:       len(groupItems),
			RenameCommands:   commands,
			AutomaticSkipped: automaticSkipped,
		})
	}

	sort.Slice(plans, func(i, j int) bool {
		if plans[i].TotalItems != plans[j].TotalItems {
			return plans[i].TotalItems > plans[j].TotalItems
		}
		return plans[i].Canonical < plans[j].Canonical
	})
	return plans
}

// tagAuditCleanSpacing reports whether a tag is trimmed and single-spaced.
func tagAuditCleanSpacing(tag string) bool {
	return tag == strings.Join(strings.Fields(tag), " ")
}

// tagAuditCanonicalName picks the group's canonical spelling for the given
// (already-resolved) policy. Frequency picks the most-used spelling; among
// equally used ones a trimmed, single-spaced spelling wins over a damaged one,
// and the alphabetic order of sort.Slice above decides the rest. The case
// policies instead rewrite the group's normalized name (lowercase,
// single-spaced) into one consistent convention, independent of which
// spelling happens to be most common -- that's the point of --prefer: one
// convention across the whole library, not a per-group popularity contest.
func tagAuditCanonicalName(prefer tagAuditPrefer, normalized string, tags []countedTag) string {
	switch prefer {
	case tagAuditPreferSentence:
		return tagAuditSentenceCase(normalized)
	case tagAuditPreferTitle:
		return tagAuditTitleCase(normalized)
	case tagAuditPreferLower:
		return normalized
	default:
		for _, tag := range tags {
			if tag.count != tags[0].count {
				break
			}
			if tagAuditCleanSpacing(tag.name) {
				return tag.name
			}
		}
		return tags[0].name
	}
}

func tagAuditSentenceCase(normalized string) string {
	r := []rune(normalized)
	if len(r) == 0 {
		return normalized
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

func tagAuditTitleCase(normalized string) string {
	words := strings.Fields(normalized)
	for i, word := range words {
		r := []rune(word)
		if len(r) == 0 {
			continue
		}
		r[0] = unicode.ToUpper(r[0])
		for j := 1; j < len(r); j++ {
			if tagAuditTitleBoundary(r, j-1) {
				r[j] = unicode.ToUpper(r[j])
			}
		}
		words[i] = string(r)
	}
	return strings.Join(words, " ")
}

// tagAuditTitleBoundary identifies punctuation that conventionally starts a
// new word inside a title-case token. An apostrophe starts a word only for
// one-letter prefixes such as O'Brien; ordinary contractions such as don't
// remain a single word.
func tagAuditTitleBoundary(r []rune, separator int) bool {
	switch r[separator] {
	case '/', '-':
		return true
	case '\'', '’':
		return separator == 1 && unicode.IsLetter(r[0])
	default:
		return unicode.Is(unicode.Dash, r[separator])
	}
}

func normalizeTagAuditName(tag string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(tag)), " "))
}

func quoteTagAuditCommandArg(value string) string {
	value = strings.ReplaceAll(value, "\r", `\r`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// copyableCommand returns command as a line to copy, or a comment when one of
// the names it renames holds control characters: they can drive the terminal,
// and a cleaned command would name something else.
func copyableCommand(command string, names ...string) string {
	for _, name := range names {
		if sanitizeForTerminal(name) != name {
			return "# a name holds control characters, so there is no command to copy: " + sanitizeForTerminal(command)
		}
	}
	return command
}

func printTagAuditReport(cmd *cobra.Command, flags *rootFlags, totalTags int, plans []tagAuditPlan, prefer tagAuditPrefer) error {
	fmt.Fprintln(cmd.OutOrStdout(), bold("Summary"))
	fmt.Fprintf(cmd.OutOrStdout(), "%s  %d\n", dim("total tags:"), totalTags)
	fmt.Fprintf(cmd.OutOrStdout(), "%s  %d\n\n", dim("duplicate groups:"), len(plans))
	fmt.Fprintln(cmd.OutOrStdout(), bold("Merge plan"))
	if len(plans) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No duplicate tag groups found.")
		return nil
	}
	fixCommand := "zotio tags audit fix --yes"
	if prefer != tagAuditPreferFrequency {
		fixCommand += " --prefer " + string(prefer)
	}
	fixCommand = libraryScopedCommand(flags, fixCommand)
	fmt.Fprintf(cmd.OutOrStdout(),
		"Run %s to apply every rename below in one batch. `tags audit fix` previews by default and writes only with --yes. The individual commands below remain a manual escape hatch for renaming groups one at a time.\n\n",
		bold(fixCommand))
	for _, plan := range plans {
		if plan.AutomaticSkipped {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", dim(fmt.Sprintf(
				"# %s carries an automatic (type 1) tag; kept the frequency canonical instead of --prefer %s",
				sanitizeForTerminal(plan.Canonical), prefer)))
		}
		commands := plan.RenameCommands
		for _, alias := range plan.Aliases {
			if tagOrOperatorRE.MatchString(alias) {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\n", dim(fmt.Sprintf(
					"# only `tags audit fix` can rename %s: tag search reads ' || ' as OR", sanitizeForTerminal(alias))))
				continue
			}
			fmt.Fprintln(cmd.OutOrStdout(), copyableCommand(commands[0], plan.Canonical, alias))
			commands = commands[1:]
		}
	}
	return nil
}
