// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "slices"

// healthGroupMembers returns the sorted members of a duplicate or tag-drift
// group: item keys, or tag spellings. Members are not part of the group's
// identity, so a group that shrinks or changes order stays known; they are
// compared beside it, so a group that gains one is new again. It returns nil
// for every other finding.
func healthGroupMembers(f Finding) []string {
	var members []string
	switch f.Kind {
	case "duplicate_candidates":
		keys, _ := f.Evidence["keys"].([]string)
		members = append(members, keys...)
	case "tag_drift":
		// Which spelling is canonical can change; the set of them does not.
		aliases, _ := f.Evidence["aliases"].([]string)
		members = append(members, aliases...)
		if canonical := sqlStringValue(f.Evidence["canonical"]); canonical != "" {
			members = append(members, canonical)
		}
	}
	slices.Sort(members)
	return slices.Compact(members)
}

// healthGroupGained reports whether f holds a member that known lacks. An
// empty known means the members were never recorded (a baseline of an older
// release), so nothing can be said and the group stays known.
func healthGroupGained(f Finding, known []string) bool {
	if len(known) == 0 {
		return false
	}
	// The writer sorts members, but version-1 baselines allow any order.
	if !slices.IsSorted(known) {
		known = slices.Clone(known)
		slices.Sort(known)
	}
	for _, member := range healthGroupMembers(f) {
		for len(known) > 0 && known[0] < member {
			known = known[1:]
		}
		if len(known) == 0 || known[0] != member {
			return true
		}
	}
	return false
}

// healthGroupMembersByIdentity indexes the members of every group in findings
// by finding identity, as a baseline file records them.
func healthGroupMembersByIdentity(findings []Finding) map[string][]string {
	out := make(map[string][]string)
	for _, f := range findings {
		if members := healthGroupMembers(f); len(members) > 0 {
			out[watchHealthFindingKey(f)] = members
		}
	}
	return out
}

// watchHealthFindingIsNew applies the baseline's rule to two watch cycles: f
// is new when seen lacks its identity or its group gained a member since.
func watchHealthFindingIsNew(f Finding, seen map[string]Finding) bool {
	prior, ok := seen[watchHealthFindingKey(f)]
	return !ok || healthGroupGained(f, healthGroupMembers(prior))
}
