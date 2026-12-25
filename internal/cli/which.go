// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// whichEntry is one row of the which ranking corpus. Curated entries are a
// hand-written feature index maintained alongside the user-facing skill and
// docs; buildWhichIndex supplements it with every runnable command in the live
// Cobra tree. This keeps curated natural-language matches focused while still
// making uncurated commands reachable by their own name and Short description.
type whichEntry struct {
	Command      string   `json:"command"`
	Description  string   `json:"description"`
	Group        string   `json:"group,omitempty"`
	WhyItMatters string   `json:"why_it_matters,omitempty"`
	Aliases      []string `json:"aliases,omitempty"`
	Curated      bool     `json:"-"`
}

// whichIndex is the curated list of capabilities this CLI advertises as
// its hero features. Endpoint-level commands are discoverable via
// `--help`; `which` exists to resolve a natural-language capability
// query to one of the commands the skill says matter most.
var whichIndex = []whichEntry{
	// Library trust & health — catch the reference problems that break downstream.
	{Command: "library health", Description: "Ranked, CI-gateable health report: citekey conflicts, duplicates, missing metadata, tag drift, broken attachments — with --for presets for citation or systematic-review readiness.", Group: "Library trust & health", WhyItMatters: "Run this before any bibliography export or screening handoff; gate CI with --fail-on (exit 11) and publish a shields.io badge with --badge."},
	{Command: "library prisma", Description: "PRISMA 2020 identification-stage counts for a screening corpus: records identified (per source database), projected duplicate removals, projected records after deduplication — scoped to a collection or tag.", Group: "Library trust & health", WhyItMatters: "Arrive at Rayyan or ASReview with PRISMA 2020 identification counts; the removal and after-deduplication figures project what resolving the duplicate clusters now present would remove, so resolve them before you report them as removed."},
	{Command: "items duplicates", Description: "Detect likely duplicate items by DOI or normalized title, then merge them safely with `duplicates resolve` — preview-first.", Group: "Library trust & health", WhyItMatters: "Duplicates corrupt PRISMA counts and double-cite sources; resolve them before they reach a manuscript."},
	{Command: "items retract-check", Description: "Find retracted papers in your library: checks every DOI-bearing item against Crossref's Retraction Watch data — retractions, expressions of concern, and corrections, with notice DOIs and dates.", Group: "Library trust & health", WhyItMatters: "Citing a retracted paper is a career-level embarrassment; catch it before a reviewer does (also gates library health via --check-retractions)."},
	{Command: "collections gaps", Description: "Rank the papers your collection cites most that are missing from your library — citation-graph gap analysis via OpenCitations and Semantic Scholar.", Group: "Library trust & health", WhyItMatters: "A reviewer will ask why you didn't cite the field's most-cited work; find the gap before they do, then import doi it."},
	{Command: "tags audit", Description: "Find and fix tag drift: groups tags that differ only by case or variant, shows item counts, and generates ready-to-run merge commands.", Group: "Library trust & health", WhyItMatters: "Use this before any literature review handoff to clean up tag taxonomy; dirty tags produce unreliable filtered exports."},
	{Command: "items audit", Description: "Count and list items missing PDFs, abstracts, DOIs, or tags — one command for a complete metadata health report.", Group: "Library trust & health", WhyItMatters: "Use this before a systematic review export to identify items that need metadata enrichment."},
	{Command: "items missing-pdf", Description: "List journal articles and book chapters that have no attached PDF — your download queue, ready to script.", Group: "Library trust & health", WhyItMatters: "Use this to batch-generate a download list for Unpaywall or Sci-Hub scripts."},
	{Command: "search", Description: "Search synced metadata, or use --fulltext to resolve matching PDF text to parent papers with attachment keys and snippets.", Group: "Library trust & health", WhyItMatters: "Find the paper that contains a passage without opening each PDF or accepting an opaque attachment hit."},
	{Command: "library stats", Description: "See item types, publication years, top journals, PDF coverage, and item intake grouped by month or year.", Group: "Library trust & health", WhyItMatters: "Use this to understand the shape, bias, and growth of a library before a systematic review or citation audit."},
	{Command: "schema drift", Description: "Detect what a Zotero upgrade changed: new or removed item types, fields, and creator fields vs a saved baseline.", Group: "Library trust & health", WhyItMatters: "Use this after upgrading Zotero to find item types or fields a new version added that your tooling may not model yet."},

	// Safe writes & import — preview-first change with an undo trail.
	{Command: "import scan", Description: "Read-only triage of a folder of PDFs against your library (new vs duplicate vs attach-candidate). Follow with import resolve to fetch metadata and import apply to create schema-valid items from an editable manifest.", Group: "Safe writes & import", WhyItMatters: "Bulk-import without making a mess — every create is previewed, deduplicated, and schema-validated before it touches your library."},
	{Command: "import doi", Description: "Turn a DOI, PMID, arXiv ID, or ISBN into a schema-valid Zotero item — one command per identifier (import doi|pmid|arxiv|isbn).", Group: "Safe writes & import", WhyItMatters: "Add a paper from a citation you found without opening a browser or hand-typing metadata."},
	{Command: "items find", Description: "Resolve a DOI, ISBN, PMID, arXiv ID, citation key, URL, OpenAlex work ID, or exact title against the local mirror — and when an exact title matches nothing, list the closest titles in the library with a similarity score, so a typo is distinguishable from an absent paper.", Group: "Safe writes & import", WhyItMatters: "Check whether a paper already exists before an import creates a duplicate; a mistyped title reports near titles to confirm instead of a bare empty answer."},
	{Command: "items enrich", Description: "Fill missing DOIs and abstracts from CrossRef, OpenAlex, or Semantic Scholar; fill missing citation fields from CrossRef; and attach open-access PDFs from Unpaywall — preview-first, with provenance.", Group: "Safe writes & import", WhyItMatters: "Turn audit findings into applied fixes; --validate reports CrossRef citation discrepancies and OpenCitations DOI registration failures without writing."},
	{Command: "attachments add", Description: "Attach a local PDF (or any file) to an existing item as a synced stored attachment via the Zotero Web API upload protocol by default — preview-first and retry-safe (an identical retry no-ops instead of duplicating); --via connector selects the opt-in desktop route instead.", Group: "Safe writes & import", WhyItMatters: "Close the missing-PDF loop: a file you already hold becomes a proper synced attachment without touching the desktop client on the default route, while the opt-in connector route needs Zotero desktop running and trashes a temporary parent after the move."},
	{Command: "items preprint-check", Description: "Find arXiv preprints that have since been published in a journal (via CrossRef) — and upgrade them with the published DOI using `preprint-check fix`, preview-first.", Group: "Safe writes & import", WhyItMatters: "Citing a preprint when a journal version exists undermines a bibliography; this catches and fixes it in one pass."},
	{Command: "journal undo", Description: "Applied mutation-envelope runs are journaled; `journal undo <run-id>` reverses supported tag, collection-membership, item-create, and `items enrich` runs (a field is restored only while it still holds the value enrich wrote), and refuses the rest.", Group: "Safe writes & import", WhyItMatters: "Batch writes are only safe when you can see what ran and take it back; this is the take-it-back."},

	// Agent & automation surface — trustworthy context for scripts, CI, and MCP hosts.
	{Command: "items summarize", Description: "Assemble a bounded, synthesis-ready context bundle for an item or collection — citation, abstract, your annotations, a capped fulltext excerpt — without ever calling a model.", Group: "Agent & automation surface", WhyItMatters: "Hand an LLM exactly the high-signal context it needs for a literature synthesis, bounded and provenance-tagged."},
	{Command: "items similar", Description: "Rank locally similar papers with explainable signals: shared collections, tags, creators, publication venue, and rare-word fulltext overlap — no embeddings or network calls.", Group: "Agent & automation surface", WhyItMatters: "Find nearby papers for literature synthesis from the synced mirror, with human-readable reasons for every recommendation."},
	{Command: "export snapshot", Description: "Reproducible, resumable full-library export (JSONL) with a lockfile recording each item's key, version, and content hash.", Group: "Agent & automation surface", WhyItMatters: "Prove what changed between two review handoffs by diffing lockfiles instead of eyeballing exports."},
	{Command: "watch", Description: "Keep the local store fresh with periodic incremental syncs (--interval, --once); --health diffs library health between cycles and reports new findings to stdout or a webhook.", Group: "Agent & automation surface", WhyItMatters: "Run it in the background so agents and scripts never read stale data — and hear about new problems the cycle they appear."},
	{Command: "workflow run", Description: "Run a declarative multi-step workflow spec (JSON) in-process, with per-step status and continue-on-error control.", Group: "Agent & automation surface", WhyItMatters: "Chain sync → audit → export into one reviewable spec instead of a brittle shell script."},
	{Command: "vault sync", Description: "One-way Zotero-to-vault Obsidian/Logseq sync: one Markdown note per item, managed blocks that never clobber your prose. vault push, pull, and resolve write edits back with conflict checks.", Group: "Agent & automation surface", WhyItMatters: "Keep a PKM vault and Zotero in lockstep without losing hand-written notes on either side."},
	{Command: "init", Description: "Guided first run: detect Zotero, enable the local API, set the Web API key, first sync, and a quick health check — one command from install to working setup.", Group: "Agent & automation surface", WhyItMatters: "From install to a synced, health-checked library in under a minute; idempotent, and agent-safe under --no-input."},
	{Command: "demo", Description: "Zero-setup trial: seed a bundled sample library (34 classic papers, one genuinely retracted) and run local reads with ZOTIO_DEMO=1 --data-source local — no Zotero or API key.", Group: "Agent & automation surface", WhyItMatters: "Evaluate zotio before pointing it at a real library; force --data-source local because auto can query a running Zotero desktop."},

	// Export & citations.
	{Command: "collections export", Description: "Export an entire collection and all its subcollections as a single BibTeX or CSL-JSON file; items are included recursively and the hierarchy is not encoded.", Group: "Export & citations", WhyItMatters: "Use this to hand a complete literature snapshot to LaTeX or to another researcher without hand-collecting each subcollection."},
	{Command: "items citekey-conflicts", Description: "Find items without a Better BibTeX citation key or with duplicate keys — prevent LaTeX compilation failures before they happen.", Group: "Export & citations", WhyItMatters: "Use this before exporting BibTeX for a LaTeX manuscript to catch key conflicts that cause \\cite{} failures."},
	{Command: "items bibcheck", Description: "Check a manuscript (.tex or pandoc Markdown) against your library: every \\cite and @citekey resolved, unknown and ambiguous keys flagged.", Group: "Export & citations", WhyItMatters: "Run it before submission — unknown citekeys are LaTeX build failures waiting to happen; gate CI with --fail-on-unknown (exit 11)."},

	// Reading workflow.
	{Command: "reading-list", Description: "Surface your oldest unread papers sorted by date added — your reading backlog, oldest-first, with key, title, author, year, and item type.", Group: "Reading workflow", WhyItMatters: "Use this to fetch the next paper an agent should fetch fulltext for, or to triage a reading session."},
	{Command: "annotations export", Description: "Export all highlights and notes from a collection or tag set as a single markdown or JSON file, one section per paper.", Group: "Reading workflow", WhyItMatters: "Use this to pull a week of reading annotations into a markdown document for synthesis or AI summarization."},
	{Command: "annotations timeline", Description: "See your annotations ordered by date — find what you were reading and highlighting in any time window.", Group: "Reading workflow", WhyItMatters: "Use this to extract a week's reading highlights for synthesis or to reconstruct a research trail."},
	{Command: "items note-template", Description: "Generate a pre-filled markdown reading note with frontmatter, abstract, and annotations from the same live or local source for Obsidian or Logseq.", Group: "Reading workflow", WhyItMatters: "Use this to initialize a reading note in a PKM system without manually copying fields from the Zotero UI."},
	{Command: "items open", Description: "Jump from CLI search results directly to the item in the Zotero desktop app.", Group: "Reading workflow", WhyItMatters: "Use this after finding an item via CLI search to open it for reading without leaving the terminal flow."},
	{Command: "library wrapped", Description: "Your Zotero year in review — items added by month and type, top venues and authors, annotation activity, PDF coverage — with a shareable SVG card (--card).", Group: "Reading workflow", WhyItMatters: "The fun one: see (and share) what your reading year actually looked like, straight from the local store."},
}

// whichAliases maps a command's full path (root name stripped, e.g. "items
// move") to intent phrases that describe the operation in words a user
// might type but that never appear in the command's own Short text or a
// curated Description/WhyItMatters - "file a paper into a collection" says
// nothing like "Add, remove, or move item collection memberships". Applied
// to whichever entry ends up representing that path in buildWhichIndex,
// curated or generic, so an alias works even for a command with no
// curated write-up.
var whichAliases = map[string][]string{
	"import snapshot": {
		"restore a snapshot",
		"copy library to a group",
		"migrate library to another account",
	},
	// items move and items add-to-collection own disjoint phrasings: filing
	// into or out of a collection names add-to-collection or move, never both.
	"items move": {
		"move an item to another collection",
		"move a paper to another collection",
		"file a paper into a collection",
		"file an item into a collection",
		"organise item into collection",
		"remove an item from a collection",
	},
	"items add-to-collection": {
		"add an item to a collection",
		"add item to collection",
		"add a paper to a collection",
		"put item in collection",
		"put a paper in a collection",
		"tag item into collection",
	},
	"collections export": {
		"export bibtex for a collection",
		"export a collection",
		"export collection as bibtex",
		"export collection to csl-json",
	},
	"collections create": {
		"create a collection",
		"make a new collection",
	},
	"items tags add": {
		"add a tag to an item",
		"tag an item",
		"label an item with a tag",
	},
	"items delete": {
		"delete an item",
		"trash an item",
		"move an item to the trash",
		"move a paper to the trash",
		"move paper to trash",
		"remove an item from my library",
	},
	// Without these, a goal about a tag or a duplicate named items delete, which
	// trashes whole items.
	"tags delete": {
		"delete a tag",
		"remove a tag from the library",
	},
	"items tags remove": {
		"remove a tag from an item",
		"remove tag from item",
		"delete a tag from an item",
		"delete a tag from a paper",
	},
	"items duplicates": {
		"delete duplicate papers",
		"remove duplicate items",
		"find duplicate papers",
		"merge duplicates",
	},
	"sync": {
		"sync a group library",
	},
	"auth logout": {
		"log out",
	},
	"attachments add": {
		"attach a pdf",
		"attach a pdf to an item",
	},
	"annotations timeline": {
		"list my highlights",
	},
	"journal undo": {
		"undo that zotero change",
		"undo a zotero change",
		"undo the last zotero write",
		"roll back a zotero change",
	},
	"items missing-pdf": {
		"find papers missing pdfs",
		"find papers without a pdf",
		"which papers have no pdf",
	},
	"search": {
		"search my zotero library",
		"search my library",
		"find a paper in my zotero library",
	},
	"desktop status": {
		"is zotero running",
		"is zotero desktop open",
		"check whether zotero is running",
	},
	"desktop wait": {
		"wait for zotero to start",
		"wait until zotero is open",
		"wait for zotero desktop",
	},
}

// whichSkip lists command names invisible to the which index: meta-commands
// that don't implement a library capability (mirroring
// buildCapabilityRegistry's skip list), plus "which" itself so a capability
// query never just recommends running which again.
var whichSkip = map[string]bool{"help": true, "completion": true, "capabilities": true, "agent-context": true, "which": true}

// buildWhichIndex returns the full ranking corpus for `which`: every curated
// highlight from whichIndex (tagged Curated so whichScoreEntry can give it a
// small tie-breaking boost), plus one generic entry - command path and Short
// description - for every remaining runnable command in the live Cobra
// tree, walked the same way buildCapabilityRegistry walks it. Before this,
// only the curated entries were scored at all: a plain CRUD command absent
// from that list could never surface for any query, no matter how well its
// name or description matched the query (see report #1 finding 12 -
// "items move" and "items add-to-collection" never appeared for "add an
// item to a collection" because they were not candidates, not because they
// scored low).
func buildWhichIndex(rootCmd *cobra.Command) []whichEntry {
	seen := make(map[string]bool, len(whichIndex))
	out := make([]whichEntry, 0, len(whichIndex)+64)
	for _, e := range whichIndex {
		e.Curated = true
		e.Aliases = whichAliases[e.Command]
		out = append(out, e)
		seen[e.Command] = true
	}

	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if sub.Hidden || whichSkip[sub.Name()] {
				continue
			}
			if sub.Runnable() {
				path := strings.TrimPrefix(sub.CommandPath(), rootCmd.Name()+" ")
				if !seen[path] {
					out = append(out, whichEntry{
						Command:     path,
						Description: sub.Short,
						Aliases:     whichAliases[path],
					})
					seen[path] = true
				}
			}
			walk(sub)
		}
	}
	walk(rootCmd)
	return out
}

// whichExactAliasScore is the score an intent alias earns when it equals the
// whole query. It outweighs every incidental keyword overlap, so a phrase the
// docs and the skill advertise always resolves to the command that owns it.
const whichExactAliasScore = 50

// whichMatch pairs an index entry with its ranking score for a query.
// Higher score means stronger match. The ranker is naive (exact token
// then substring then group tag) because 20-40 entries do not need
// semantic retrieval - a ranker upgrade is a future change that would
// not break this contract.
type whichMatch struct {
	Entry whichEntry `json:"entry"`
	Score int        `json:"score"`
}

// rankWhich returns up to `limit` best matches for `query` against the
// index, sorted by descending score. Score breakdown:
//
//	+3  exact token match on the command's leaf or full path
//	+2  whole query is a substring of the command or the description
//	+2  per meaningful query token found in the command or description
//	+1  per meaningful query token found in why-it-matters
//	+1  group tag contains a query token
//	+6  the query and a curated intent alias are substrings of each other
//	+3  per meaningful query token shared with a curated intent alias
//	+50 the query equals a curated intent alias exactly
//	+1  curated (hero-feature) entry, once any of the above matched
//
// Alias points count once per command, from its best-matching alias.
//
// The ranker scores each meaningful query token over the description and
// why-it-matters so goal-phrase queries like "retracted papers" and
// "check manuscript" can match. Intent aliases (see whichAliases) extend
// this to phrasings that share no words with the command's own text at
// all, such as "file a paper into a collection" for `items move`.
func rankWhich(index []whichEntry, query string, limit int) []whichMatch {
	if limit <= 0 {
		limit = 3
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		out := make([]whichMatch, 0, len(index))
		for _, e := range index {
			out = append(out, whichMatch{Entry: e, Score: 0})
		}
		return out
	}
	qTokens := strings.Fields(q)

	scored := make([]whichMatch, 0, len(index))
	for _, e := range index {
		score := whichScoreEntry(e, q, qTokens)
		scored = append(scored, whichMatch{Entry: e, Score: score})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})
	// Drop zero-score matches when the query was non-empty; agents
	// branching on exit code rely on "no match" meaning no confidence.
	filtered := scored[:0]
	for _, m := range scored {
		if m.Score > 0 {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

// whichStopwords are query tokens too generic to signal intent; they are
// ignored by the per-token scorer so "how can I find the..." doesn't
// inflate every entry.
var whichStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "are": true, "you": true,
	"your": true, "how": true, "can": true, "not": true, "with": true,
	"what": true, "all": true, "any": true, "get": true, "use": true,
}

func whichScoreEntry(e whichEntry, query string, qTokens []string) int {
	score := 0
	cmd := strings.ToLower(e.Command)
	cmdTokens := strings.Fields(cmd)
	desc := strings.ToLower(e.Description)
	why := strings.ToLower(e.WhyItMatters)
	group := strings.ToLower(e.Group)

	// Exact token match on the command path (any token).
	for _, qt := range qTokens {
		for _, ct := range cmdTokens {
			if qt == ct {
				score += 3
				break
			}
		}
	}
	// Whole-query substring bonuses (covers hyphenated leaves and phrases).
	if strings.Contains(cmd, query) {
		score += 2
	}
	if strings.Contains(desc, query) {
		score += 2
	}
	// Per-token substring scoring over command, description, and why-it-matters.
	for _, qt := range qTokens {
		if len(qt) < 3 || whichStopwords[qt] {
			continue
		}
		if strings.Contains(cmd, qt) || strings.Contains(desc, qt) {
			score += 2
		}
		if why != "" && strings.Contains(why, qt) {
			score += 1
		}
	}
	// Group tag match.
	if group != "" {
		for _, qt := range qTokens {
			if strings.Contains(group, qt) {
				score += 1
				break
			}
		}
	}
	// Intent alias match: a curated phrasing of this operation that shares
	// no words with the command's own name or description (see the
	// whichAliases doc comment). Only the best-matching alias counts: a
	// command with many near-duplicate phrasings must not outscore the right
	// command because one query token matched in every alias. An alias equal
	// to the whole query is a curated answer for that exact phrase and wins.
	normalizedQuery := strings.Join(qTokens, " ")
	bestAlias := 0
	for _, alias := range e.Aliases {
		alias = strings.ToLower(alias)
		if alias == "" {
			continue
		}
		aliasScore := 0
		if strings.Join(strings.Fields(alias), " ") == normalizedQuery {
			aliasScore += whichExactAliasScore
		}
		if strings.Contains(alias, query) || strings.Contains(query, alias) {
			aliasScore += 6
		}
		aliasTokens := strings.Fields(alias)
		for _, qt := range qTokens {
			if len(qt) < 3 || whichStopwords[qt] {
				continue
			}
			for _, at := range aliasTokens {
				if qt == at {
					aliasScore += 3
					break
				}
			}
		}
		if aliasScore > bestAlias {
			bestAlias = aliasScore
		}
	}
	score += bestAlias
	// Curated (hero-feature) entries get a small tie-breaking boost over a
	// generic entry with equal keyword overlap, but only once something
	// else already matched - an unrelated query must not surface every
	// curated entry by default.
	if score > 0 && e.Curated {
		score++
	}
	return score
}

func newWhichCmd(flags *rootFlags) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "which [query]",
		Short: "Find the command that implements a capability",
		Annotations: map[string]string{
			"zotio:typed-exit-codes": "0,2",
		},
		Long: `which resolves a natural-language capability query (for example, "export bibtex for a collection" or "find papers missing PDFs") to the best matching command from this CLI's curated feature index.

Exit codes:
  0  at least one match found
  2  no confident match - the query did not score against any indexed capability; fall back to '--help' or 'search'. Under --json or --agent the output is {"matches":[]}`,
		Example: `  zotio which "export bibtex for a collection"
  zotio which "find papers missing PDFs"
  zotio which --limit 1 "undo that Zotero change"
  zotio which                                # list the full capability index`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", limit); err != nil {
				return err
			}
			index := buildWhichIndex(cmd.Root())
			if len(index) == 0 {
				return usageErr(fmt.Errorf("this CLI has no curated capability index; run '--help' to see every command"))
			}
			query := strings.Join(args, " ")
			rankLimit := limit
			if rankLimit == 0 {
				rankLimit = len(index)
			}
			matches := rankWhich(index, query, rankLimit)

			// Empty query returns the whole index at score 0 (listing mode).
			if strings.TrimSpace(query) == "" {
				return renderWhich(cmd, flags, rankWhichAll(index))
			}

			if len(matches) == 0 {
				// A miss exits 2 in every output mode. Under --json the empty
				// matches envelope is printed first, so agents can read
				// `matches.length == 0` without parsing an error message; the
				// error is marked rendered so the central printer does not add a
				// second JSON object.
				missErr := usageErr(fmt.Errorf("no match for %q; try '%s --help' for the full command list", query, cmd.Root().Name()))
				if flags.asJSON {
					if err := printJSONFiltered(cmd.OutOrStdout(), map[string]any{
						"matches": []whichMatch{},
					}, flags); err != nil {
						return err
					}
					return markRendered(missErr)
				}
				return missErr
			}
			return renderWhich(cmd, flags, matches)
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 3, "Maximum number of matches to return (0 = no limit)")
	return cmd
}

// rankWhichAll is a narrow helper used by the "empty query lists the
// index" path. It returns every entry in declaration order at score 0
// so the render path treats them uniformly.
func rankWhichAll(index []whichEntry) []whichMatch {
	out := make([]whichMatch, 0, len(index))
	for _, e := range index {
		out = append(out, whichMatch{Entry: e, Score: 0})
	}
	return out
}

func renderWhich(cmd *cobra.Command, flags *rootFlags, matches []whichMatch) error {
	w := cmd.OutOrStdout()
	// Output shape follows the same rule as every other generated
	// command: JSON when the caller asked for it OR when stdout is not
	// a terminal; table when a human is looking.
	asJSON := flags.asJSON
	if !asJSON && !isTerminal(w) {
		asJSON = true
	}
	if asJSON {
		// JSON envelope: {matches: [...]}. The wrap is critical:
		// printJSONFiltered's --compact path uses compactListFields
		// (allowlist) for top-level arrays, which would strip
		// entry/score keys; routing through compactObjectFields
		// (blocklist) via an object envelope preserves them.
		if matches == nil {
			matches = []whichMatch{}
		}
		return printJSONFiltered(w, map[string]any{"matches": matches}, flags)
	}
	rows := make([][]string, 0, len(matches))
	for _, m := range matches {
		rows = append(rows, []string{m.Entry.Command, strconv.Itoa(m.Score), m.Entry.Description})
	}
	return flags.printTable(cmd, []string{"command", "score", "description"}, rows)
}
