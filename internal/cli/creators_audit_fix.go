// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

type creatorAuditFixPlan struct {
	alias     string
	canonical string
	itemKeys  map[string]bool
	tier      creatorVariantTier
}

type creatorRenameUpdate struct {
	key string
	// renames is the alias->canonical display-name mapping to apply to this
	// item's creators array. Both `creators audit fix` (possibly several
	// aliases folded into one item write) and `creators rename` (always a
	// single alias) populate it identically so both share the write-plane
	// apply path below.
	renames map[string]string
	// version is the read plane's object version, recorded for the plan only.
	// The write precondition is resolved from the write plane at apply time
	// (see applyCreatorRenameUpdate) because the two planes do not share a
	// version space.
	version any
	// changes describes the rename(s) for the plan preview, computed from the
	// read plane at plan time. The write itself recomputes the creators array
	// from a fresh write-plane read rather than trusting this.
	changes []mutation.Change
}

func newCreatorsAuditFixCmd(flags *rootFlags) *cobra.Command {
	var flagScope string
	var flagMaps []string

	cmd := &cobra.Command{
		Use:   "fix",
		Short: "Apply safe creator variant renames from creators audit",
		Long: `Apply safe creator variant renames from creators audit through the shared
mutation preview/apply envelope.

By default this previews item writes without sending network mutations. Pass --yes
to apply. Tier-1 exact-normalized groups are planned automatically. Tier-2
initial/full-name groups are planned only for explicit repeatable mappings such
as --map "J. Smith=John Smith". A mapping replaces the automatic rename of its
alias, and automatic renames onto that alias follow it. Tier-3 ambiguous groups
are never planned.

Creator renames PATCH each affected item with its full creators array and a
version precondition, preserving creatorType, creator order, and unrelated
creators. Applied creator renames are journaled for audit history, but journal
undo does not reverse them because ordered creator-array inverses are not
supported.`,
		Example: `  # Previews also need --allow-destructive to show ok:true
  zotio creators audit fix --allow-destructive
  zotio creators audit fix --map "J. Smith=John Smith" --allow-destructive
  zotio creators audit fix --scope collection:ABCD2345 --allow-destructive --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			explicitMaps, err := parseCreatorAuditFixMaps(flagMaps)
			if err != nil {
				return usageErr(err)
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if rawDB == nil {
				return preconditionErr(fmt.Errorf("no local data. Run '%s' first", libraryScopedCommand(flags, "zotio sync")))
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			spec, err := parseScopeSpec(flagScope)
			if err != nil {
				return usageErr(err)
			}
			scope, err := resolveScopeLive(cmd.Context(), flags, db, spec)
			if err != nil {
				return err
			}
			if scope.Precondition != "" {
				return scopePreconditionErr(cmd.Context(), cmd.OutOrStdout(), flags, commandRegistryPath(cmd), scope)
			}

			occurrences, err := queryCreatorAuditOccurrences(db, scope)
			if err != nil {
				return fmt.Errorf("querying creators: %w", err)
			}
			groups := buildCreatorVariantGroups(occurrences)
			plans, err := buildCreatorAuditFixPlans(groups, explicitMaps)
			if err != nil {
				return usageErr(err)
			}

			var renameApply func(creatorRenameUpdate) (string, any, error)
			ops, err := buildCreatorAuditFixOps(db, plans, creatorNameSplits(occurrences), func(update creatorRenameUpdate) (string, any, error) {
				if renameApply == nil {
					err := errors.New("write client not initialized")
					return "failed", err.Error(), err
				}
				return renameApply(update)
			})
			if err != nil {
				return err
			}

			if resolveMutationMode(flags).Apply && len(ops) > 0 {
				c, err := flags.newWriteClient()
				if err != nil {
					return err
				}
				renameApply = func(update creatorRenameUpdate) (string, any, error) {
					return applyCreatorRenameUpdate(c, update)
				}
			}

			env, runErr := runMutation(cmd.Context(), flags, "creators.audit.fix", ops)
			if scope.LocalEvaluation != "" {
				env.Warnings = append(env.Warnings, scope.LocalEvaluation)
			}
			return renderMutationResult(cmd, flags, env, runErr, func(env mutation.Envelope) string {
				action := "would fix"
				if env.Mode == "apply" {
					action = "fixed"
				}
				return fmt.Sprintf("%s %d creator item write(s)", action, env.Plan.Summary.Planned)
			})
		},
	}
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultLibrary, scopeFlagUsage)
	cmd.Flags().StringArrayVar(&flagMaps, "map", nil, "Tier-2 alias mapping alias=canonical; repeatable")
	return cmd
}

func parseCreatorAuditFixMaps(values []string) (map[string]string, error) {
	mappings := make(map[string]string, len(values))
	for _, raw := range values {
		left, right, ok := strings.Cut(raw, "=")
		if !ok {
			return nil, fmt.Errorf("--map must be alias=canonical, got %q", raw)
		}
		alias := collapseCreatorWhitespace(left)
		canonical := collapseCreatorWhitespace(right)
		if alias == "" || canonical == "" {
			return nil, fmt.Errorf("--map must have non-empty alias and canonical names, got %q", raw)
		}
		if alias == canonical {
			return nil, fmt.Errorf("--map %q does not rename anything", raw)
		}
		if _, exists := mappings[alias]; exists {
			return nil, fmt.Errorf("duplicate --map alias %q", alias)
		}
		mappings[alias] = canonical
	}
	// A cycle has no order in which its renames can be replayed one by one.
	for alias := range mappings {
		next, hops := mappings[alias], 0
		for next != alias && next != "" && hops < len(mappings) {
			next, hops = mappings[next], hops+1
		}
		if next == alias {
			return nil, fmt.Errorf("--map renames %q in a circle; give every name of the circle one target", alias)
		}
	}
	return mappings, nil
}

func buildCreatorAuditFixPlans(groups []creatorVariantGroup, explicitMaps map[string]string) ([]creatorAuditFixPlan, error) {
	plansByAlias := make(map[string]creatorAuditFixPlan)
	tier2Aliases := make(map[string]bool)

	for _, group := range groups {
		switch group.Tier {
		case creatorVariantTierExact:
			for _, member := range group.members {
				if member.Name == group.Canonical {
					continue
				}
				addCreatorAuditFixPlan(plansByAlias, creatorAuditFixPlan{
					alias:     member.Name,
					canonical: group.Canonical,
					itemKeys:  creatorVariantItemKeySet(member),
					tier:      group.Tier,
				})
			}
		case creatorVariantTierInitials:
			for _, member := range group.members {
				if member.Name == group.Canonical {
					continue
				}
				tier2Aliases[member.Name] = true
			}
		}
	}

	for alias, canonical := range explicitMaps {
		if !tier2Aliases[alias] {
			return nil, fmt.Errorf("--map alias %q was not found in any tier-2 creator_variant_initials group", alias)
		}
		// The operator's target replaces the automatic one.
		delete(plansByAlias, alias)
		for _, group := range groups {
			if group.Tier != creatorVariantTierInitials {
				continue
			}
			for _, member := range group.members {
				if member.Name != alias {
					continue
				}
				addCreatorAuditFixPlan(plansByAlias, creatorAuditFixPlan{
					alias:     alias,
					canonical: canonical,
					itemKeys:  creatorVariantItemKeySet(member),
					tier:      group.Tier,
				})
			}
		}
	}

	// An automatic rename onto a name that --map renames away follows it, so
	// one run is enough.
	for alias, plan := range plansByAlias {
		target, mapped := explicitMaps[plan.canonical]
		if _, explicit := explicitMaps[alias]; explicit || !mapped {
			continue
		}
		if target == alias {
			delete(plansByAlias, alias)
			continue
		}
		plan.canonical = target
		plansByAlias[alias] = plan
	}

	aliases := make([]string, 0, len(plansByAlias))
	for alias := range plansByAlias {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	plans := make([]creatorAuditFixPlan, 0, len(aliases))
	for _, alias := range aliases {
		plans = append(plans, plansByAlias[alias])
	}
	return plans, nil
}

func addCreatorAuditFixPlan(plansByAlias map[string]creatorAuditFixPlan, plan creatorAuditFixPlan) {
	if existing, ok := plansByAlias[plan.alias]; ok {
		for key := range plan.itemKeys {
			existing.itemKeys[key] = true
		}
		plansByAlias[plan.alias] = existing
		return
	}
	plansByAlias[plan.alias] = plan
}

func creatorVariantItemKeySet(member *creatorNameVariant) map[string]bool {
	keys := make(map[string]bool, len(member.itemKeys))
	for key := range member.itemKeys {
		keys[key] = true
	}
	return keys
}

func buildCreatorAuditFixOps(db localQueryStore, plans []creatorAuditFixPlan, splits map[string]creatorNameSplit, apply func(creatorRenameUpdate) (string, any, error)) ([]mutation.Op, error) {
	if len(plans) == 0 {
		return nil, nil
	}
	renamesByItem := make(map[string]map[string]string)
	for _, plan := range plans {
		for key := range plan.itemKeys {
			if renamesByItem[key] == nil {
				renamesByItem[key] = make(map[string]string)
			}
			renamesByItem[key][plan.alias] = plan.canonical
		}
	}

	itemKeys := make([]string, 0, len(renamesByItem))
	for key := range renamesByItem {
		itemKeys = append(itemKeys, key)
	}
	sort.Strings(itemKeys)

	ops := make([]mutation.Op, 0, len(itemKeys))
	for _, key := range itemKeys {
		item, err := loadCreatorAuditFixItem(db, key)
		if err != nil {
			return nil, fmt.Errorf("loading item %s: %w", key, err)
		}
		for alias, canonical := range renamesByItem[key] {
			renamesByItem[key][alias] = creatorRenameTarget(item, alias, canonical, splits[canonical])
		}
		update, ok, err := buildCreatorRenameUpdate(key, item, renamesByItem[key])
		if err != nil {
			return nil, fmt.Errorf("planning creator audit fix for item %s: %w", key, err)
		}
		if !ok {
			continue
		}
		updateForApply := update
		ops = append(ops, mutation.Op{
			ID:              "creators.audit.fix:" + update.key,
			Key:             update.key,
			Kind:            "creator_rename",
			ExpectedVersion: mutationExpectedVersion(update.version),
			Changes:         update.changes,
			Destructive:     true,
			Apply: func() (string, any, error) {
				return apply(updateForApply)
			},
		})
	}
	return ops, nil
}

func loadCreatorAuditFixItem(db localQueryStore, key string) (map[string]any, error) {
	rows, err := db.QueryRaw("SELECT data FROM resources WHERE resource_type='items' AND id=?", key)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("not found in local store")
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(sqlStringValue(rows[0]["data"])), &item); err != nil {
		return nil, err
	}
	return item, nil
}

func buildCreatorRenameUpdate(key string, item map[string]any, renames map[string]string) (creatorRenameUpdate, bool, error) {
	if itemKey, ok := item["key"].(string); ok && itemKey != "" {
		key = itemKey
	}
	// The read plane's version is recorded for the plan only. A row may
	// legitimately carry none: write-through strips the stale version from
	// rows it replays, and an item never pushed upstream has no write-plane
	// version at all. Requiring one here made every such item invisible to
	// creator renames; the write precondition is instead resolved from the
	// write plane at apply time (see applyCreatorRenameUpdate).
	version := item["version"]
	_, changes, changed, err := renamedItemCreators(item, renames)
	if err != nil || !changed {
		return creatorRenameUpdate{}, changed, err
	}
	return creatorRenameUpdate{key: key, version: version, renames: renames, changes: changes}, true, nil
}

func renamedItemCreators(item map[string]any, renames map[string]string) ([]any, []mutation.Change, bool, error) {
	dataObj, ok := item["data"].(map[string]any)
	if !ok {
		return nil, nil, false, fmt.Errorf("missing data object")
	}
	rawCreators, ok := dataObj["creators"].([]any)
	if !ok {
		return []any{}, nil, false, nil
	}

	renamed := make([]any, 0, len(rawCreators))
	changed := false
	changedAliases := make(map[string]string)
	becomes := make(map[string]string) // alias -> display name after the rename
	for _, rawCreator := range rawCreators {
		creatorObj, ok := rawCreator.(map[string]any)
		if !ok {
			renamed = append(renamed, rawCreator)
			continue
		}
		copied := copyCreatorObject(creatorObj)
		display := creatorDisplayNameFromObject(copied)
		if canonical, ok := renames[display]; ok {
			rewriteCreatorDisplayName(copied, canonical)
			if !reflect.DeepEqual(copied, creatorObj) {
				changed = true
				changedAliases[display] = canonical
				becomes[display] = creatorDisplayNameFromObject(copied)
			}
		}
		renamed = append(renamed, copied)
	}
	if !changed {
		return renamed, nil, false, nil
	}
	aliases := make([]string, 0, len(changedAliases))
	for alias := range changedAliases {
		aliases = append(aliases, alias)
	}
	// The write renames every creator from its original name, but the mirror
	// replays the changes one by one. With X -> Y and Y -> Z on one item, Y
	// must go first or the replay turns X into Z.
	depth := func(alias string) int {
		n := 0
		for next, ok := becomes[alias]; ok && n < len(becomes); next, ok = becomes[next] {
			n++
		}
		return n
	}
	sort.Slice(aliases, func(i, j int) bool {
		if di, dj := depth(aliases[i]), depth(aliases[j]); di != dj {
			return di < dj
		}
		return aliases[i] < aliases[j]
	})
	changes := make([]mutation.Change, 0, len(aliases))
	for _, alias := range aliases {
		changes = append(changes, mutation.Change{Field: "creators", Remove: alias, Add: changedAliases[alias]})
	}
	return renamed, changes, true, nil
}

func copyCreatorObject(creator map[string]any) map[string]any {
	copied := make(map[string]any, len(creator))
	for k, v := range creator {
		copied[k] = v
	}
	return copied
}

func creatorDisplayNameFromObject(creator map[string]any) string {
	firstName, _ := creator["firstName"].(string)
	lastName, _ := creator["lastName"].(string)
	name, _ := creator["name"].(string)
	display, _, _ := creatorDisplayParts(firstName, lastName, name)
	return display
}

// rewriteCreatorDisplayName gives creator the display name displayName. The
// result depends only on the two arguments, so the write-plane PATCH and the
// mirror write-through, which both call it, produce the same record.
//
// A display name does not say where the surname starts, so the stored creator
// does where it can: a single-field name stays single-field; "Last, First" is
// an explicit split; otherwise the old surname (or given name, with a surname
// of as many words as before) is kept. Only a name that shares neither is split
// at its last space. Renaming to the current display name changes nothing.
func rewriteCreatorDisplayName(creator map[string]any, displayName string) {
	if collapseCreatorWhitespace(displayName) == creatorDisplayNameFromObject(creator) {
		return
	}
	if name, ok := creator["name"].(string); ok && collapseCreatorWhitespace(name) != "" {
		creator["name"] = displayName
		delete(creator, "firstName")
		delete(creator, "lastName")
		return
	}
	oldFirst, _ := creator["firstName"].(string)
	oldLast, _ := creator["lastName"].(string)
	oldFirst, oldLast = collapseCreatorWhitespace(oldFirst), collapseCreatorWhitespace(oldLast)
	firstName, lastName := splitCreatorDisplayName(displayName, oldFirst, oldLast)
	delete(creator, "name")
	delete(creator, "firstName")
	delete(creator, "lastName")
	if firstName == "" || lastName == "" {
		// Zotero refuses firstName or lastName without the other; a name of one
		// part goes in the single field.
		creator["name"] = firstName + lastName
		return
	}
	creator["firstName"] = firstName
	creator["lastName"] = lastName
}

// creatorNameSuffixes follow a surname, with or without a comma.
var creatorNameSuffixes = []string{"jr", "sr", "ii", "iii", "iv", "md", "phd", "esq"}

func splitCreatorDisplayName(displayName, oldFirst, oldLast string) (first, last string) {
	comma := strings.Contains(displayName, ",")
	if oldFirst == "" && oldLast != "" {
		// Stored as a surname only (institutions). It splits only when the
		// comma form keeps that surname ("Müller" -> "Müller, Hans") or
		// reorders the very same words ("John Smith" -> "Smith, John").
		if comma {
			first, last = parseCreatorSingleName(displayName)
			if strings.EqualFold(last, oldLast) || strings.EqualFold(collapseCreatorWhitespace(first+" "+last), oldLast) {
				return first, last
			}
		}
		return "", displayName
	}
	words := strings.Fields(displayName)
	cut := len(words) - len(strings.Fields(oldLast))
	if oldLast != "" && cut >= 0 {
		given, surname := strings.Join(words[:cut], " "), strings.Join(words[cut:], " ")
		switch {
		case comma:
			// "John Smith, Jr." keeps the surname "Smith Jr."; any other comma
			// that the old surname lacks separates "Last, First".
			_, suffix, _ := strings.Cut(surname, ",")
			isSuffix := slices.Contains(creatorNameSuffixes, strings.ReplaceAll(normalizeCreatorAuditText(suffix), " ", "")) || strings.Contains(oldLast, ",")
			if cut > 0 && isSuffix && !strings.Contains(given, ",") && normalizeCreatorAuditText(surname) == normalizeCreatorAuditText(oldLast) {
				return given, surname
			}
		case strings.EqualFold(surname, oldLast), given != "" && strings.EqualFold(given, oldFirst):
			return given, surname
		}
	}
	return parseCreatorSingleName(displayName)
}

// creatorNameSplit is where a stored record says a display name divides.
type creatorNameSplit struct{ first, last string }

// creatorNameSplits maps each display name to the split its records store:
// the most frequent one, then the longer surname. Single-field names without a
// comma and one-part names carry no split.
func creatorNameSplits(occurrences []*creatorOccurrence) map[string]creatorNameSplit {
	counts := make(map[string]map[creatorNameSplit]int)
	for _, occ := range occurrences {
		if occ.SingleField || occ.FirstName == "" || occ.LastName == "" {
			continue
		}
		if counts[occ.DisplayName] == nil {
			counts[occ.DisplayName] = make(map[creatorNameSplit]int)
		}
		counts[occ.DisplayName][creatorNameSplit{occ.FirstName, occ.LastName}]++
	}
	splits := make(map[string]creatorNameSplit, len(counts))
	for display, bySplit := range counts {
		var best creatorNameSplit
		for split, n := range bySplit {
			switch {
			case n < bySplit[best]:
			case n > bySplit[best], len(split.last) > len(best.last),
				len(split.last) == len(best.last) && split.last > best.last:
				best = split
			}
		}
		splits[display] = best
	}
	return splits
}

// creatorRenameTarget is the name to rename alias to on item: canonical, or its
// "Last, First" form when a two-part record on the item would otherwise not get
// the split the canonical records store. The split travels inside the name so
// that the plan shows it and the write and the mirror replay agree on it. A
// one-field record under the same alias would take that form literally, so the
// item then keeps the plain name. A canonical surname that holds a comma has no
// "Last, First" form: a record that cannot get it keeps its name (alias is
// returned) rather than have the comma read as a separator.
func creatorRenameTarget(item map[string]any, alias, canonical string, split creatorNameSplit) string {
	if split.last == "" {
		return canonical
	}
	data, _ := item["data"].(map[string]any)
	creators, _ := data["creators"].([]any)
	resplit, oneField := false, false
	for _, raw := range creators {
		creator, ok := raw.(map[string]any)
		if !ok || creatorDisplayNameFromObject(creator) != alias {
			continue
		}
		name, _ := creator["name"].(string)
		first, _ := creator["firstName"].(string)
		if collapseCreatorWhitespace(name) != "" || collapseCreatorWhitespace(first) == "" {
			oneField = true
			continue
		}
		copied := copyCreatorObject(creator)
		rewriteCreatorDisplayName(copied, canonical)
		if copied["firstName"] != split.first || copied["lastName"] != split.last {
			resplit = true
		}
	}
	switch {
	case resplit && strings.Contains(split.last, ","):
		return alias
	case resplit && !oneField:
		return split.last + ", " + split.first
	default:
		return canonical
	}
}

// applyCreatorRenameUpdate performs the rename(s) against the write plane.
//
// It deliberately re-reads the item from the write plane instead of PATCHing
// the creators array captured at plan time. Plan-time state comes from the
// read plane (the local desktop API), whose object versions live in a
// different version space and are empty for items never pushed upstream — so
// the plan-time version yields no If-Unmodified-Since-Version header and
// Zotero refuses the write outright ("Either If-Unmodified-Since-Version or
// object version property must be provided for key-based writes"). Re-reading
// also means the PATCH replaces the write plane's own creators array rather
// than overwriting it with a stale copy. Mirrors applyTagRenameUpdate in
// tags_rename.go.
func applyCreatorRenameUpdate(c *client.Client, update creatorRenameUpdate) (string, any, error) {
	path := replacePathParam("/items/{itemKey}", "itemKey", update.key)
	currentData, currentVersion, err := c.GetFromWriteBaseWithVersion(path, nil)
	if err != nil {
		return "failed", err.Error(), err
	}
	var current map[string]any
	if err := json.Unmarshal(currentData, &current); err != nil {
		wrapped := fmt.Errorf("parsing item %s from the write plane: %w", update.key, err)
		return "failed", wrapped.Error(), wrapped
	}
	creators, _, changed, err := renamedItemCreators(current, update.renames)
	if err != nil {
		wrapped := fmt.Errorf("item %s: %w", update.key, err)
		return "failed", wrapped.Error(), wrapped
	}
	if !changed {
		aliases := make([]string, 0, len(update.renames))
		for alias := range update.renames {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		return "no_op", map[string]any{
			"code":    "creator_absent",
			"message": fmt.Sprintf("item no longer carries creator name(s) %s on the write plane", strings.Join(aliases, ", ")),
			"from":    aliases,
		}, nil
	}

	// Defence in depth: nothing may PATCH without a precondition. Zotero
	// refuses such a write anyway ("Either If-Unmodified-Since-Version or
	// object version property must be provided for key-based writes"); failing
	// here reports the real cause instead of relaying that opaque message.
	if currentVersion <= 0 {
		err := fmt.Errorf("no write-plane version for item %s; refusing to write without an If-Unmodified-Since-Version precondition", update.key)
		return "failed", err.Error(), err
	}
	return patchWithVersionGuard(c, path, map[string]any{"creators": creators}, currentVersion)
}
