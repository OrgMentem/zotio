// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// --providers for `items enrich`: which providers a run consults.

package cli

import (
	"fmt"
	"sort"
	"strings"
)

// enrichModes is the set of enrichment modes one run selected.
type enrichModes struct {
	doi, abstract, pdf, citation, subjects, mesh, validate bool
}

// used lists, per selected mode flag, the providers that mode consults,
// in the order it asks them.
func (m enrichModes) used() []struct {
	flag      string
	providers []string
} {
	type mode = struct {
		flag      string
		providers []string
	}
	var out []mode
	add := func(on bool, flag string, providers ...string) {
		if on {
			out = append(out, mode{flag, providers})
		}
	}
	add(m.doi, "--missing-doi", providerCrossRef, providerOpenAlex, providerSemanticScholar)
	add(m.abstract, "--missing-abstract", providerCrossRef, providerOpenAlex, providerSemanticScholar)
	add(m.pdf, "--missing-pdf/--repair-pdf", enrichProviderUnpaywall)
	add(m.citation, "--missing-citation", providerCrossRef)
	add(m.subjects, "--missing-subjects", providerOpenAlex)
	add(m.mesh, "--missing-mesh", enrichProviderPubMed)
	add(m.validate, "--validate", providerCrossRef, enrichProviderOpenCitations)
	return out
}

// enrichAllProviders are the names --providers accepts.
var enrichAllProviders = []string{providerCrossRef, providerOpenAlex, providerSemanticScholar, enrichProviderUnpaywall, enrichProviderPubMed, enrichProviderOpenCitations}

// enrichDisableFlags names the flags that switch a provider off.
var enrichDisableFlags = map[string]string{
	providerOpenAlex:        "--no-openalex",
	providerSemanticScholar: "--no-semantic-scholar",
}

// enrichProviderSelection computes the providers the run will really
// consult: those --providers names (every provider the modes use when it is
// empty), minus those a --no-* flag switches off. An unknown name, a named
// provider no selected mode uses or a --no-* flag switches off, or a selected
// mode left with no provider is a usage error. modes must be the modes the
// run executes (--validate runs alone).
func enrichProviderSelection(raw string, modes enrichModes, disabled map[string]bool) (map[string]bool, error) {
	known := map[string]bool{}
	for _, name := range enrichAllProviders {
		known[name] = true
	}
	used := map[string]bool{}
	for _, m := range modes.used() {
		for _, p := range m.providers {
			used[p] = true
		}
	}
	effective := map[string]bool{}
	if strings.TrimSpace(raw) == "" {
		for p := range used {
			effective[p] = !disabled[p]
		}
	} else {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if !known[name] {
				return nil, usageErr(fmt.Errorf("--providers: unknown provider %q; choose from %s", name, strings.Join(enrichAllProviders, ", ")))
			}
			if !used[name] {
				return nil, usageErr(fmt.Errorf("--providers: %s is not used by the selected modes; they use %s", name, strings.Join(enrichSortedNames(used), ", ")))
			}
			if disabled[name] {
				return nil, usageErr(fmt.Errorf("--providers names %s, which %s switches off", name, enrichDisableFlags[name]))
			}
			effective[name] = true
		}
		if len(effective) == 0 {
			return nil, usageErr(fmt.Errorf("--providers: name at least one provider"))
		}
	}
	for _, m := range modes.used() {
		consulted := false
		for _, p := range m.providers {
			consulted = consulted || effective[p]
		}
		if !consulted {
			return nil, usageErr(fmt.Errorf("%s has no provider left to consult (it uses %s); check --providers, --no-openalex and --no-semantic-scholar", m.flag, strings.Join(m.providers, ", ")))
		}
	}
	for p, on := range effective {
		if !on {
			delete(effective, p)
		}
	}
	return effective, nil
}

func enrichSortedNames(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
