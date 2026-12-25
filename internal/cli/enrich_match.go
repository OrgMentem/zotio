// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// DOI match guards for `items enrich --missing-doi`.
//
// An exact title is not an identity: a preprint and its published version
// share a title and have different DOIs, and two different works can share a
// title too. Under the default "guarded" rule a title match must also agree
// with the item on the data both sides carry: the first creator's family
// name, the year (within one), and the work type. Data missing on either side
// does not block a match, with one exception: a preprint item accepts a DOI
// only with positive evidence that the candidate is a preprint. A DOI that
// any provider's evidence rejected is never accepted from another provider.

package cli

import (
	"cmp"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Canonical work types the type guard compares. Providers' labels map onto
// these; a label with no mapping is unknown and never blocks a match.
const (
	enrichWorkPreprint     = "preprint"
	enrichWorkJournal      = "journal-article"
	enrichWorkProceedings  = "proceedings-article"
	enrichWorkBook         = "book"
	enrichWorkChapter      = "book-chapter"
	enrichWorkDissertation = "dissertation"
	enrichWorkReport       = "report"
	enrichWorkDataset      = "dataset"
	enrichWorkPeerReview   = "peer-review"
	// enrichWorkPublished is a published version of unknown type: a
	// Semantic Scholar record that carries an arXiv ID next to a non-arXiv
	// DOI. It blocks a preprint item and is unknown for every other type.
	enrichWorkPublished = "published"
)

// enrichItemWorkTypes maps a Zotero item type to the work types that can be
// the same work. Zotero types not listed are unknown and do not block.
// conferencePaper also accepts book-chapter because many publishers register
// proceedings papers as chapters of a proceedings volume.
var enrichItemWorkTypes = map[string][]string{
	"preprint":        {enrichWorkPreprint},
	"journalArticle":  {enrichWorkJournal},
	"conferencePaper": {enrichWorkProceedings, enrichWorkChapter},
	"book":            {enrichWorkBook},
	"bookSection":     {enrichWorkChapter},
	"thesis":          {enrichWorkDissertation},
	"report":          {enrichWorkReport},
	"dataset":         {enrichWorkDataset},
}

// enrichArXivDOIPrefix is arXiv's own DOI prefix (DataCite); a DOI under it
// is always the preprint.
const enrichArXivDOIPrefix = "10.48550/"

// enrichPreprintDOIForms are the DOI shapes that show a work is a preprint,
// in both directions: a preprint item may take one when the provider omits
// the type, and a journal item never takes one. A registrant that registers
// only preprints counts on its prefix; one that shares its prefix with
// journals counts only on its preprint suffix form, and any other DOI under
// that prefix needs an explicit work type.
//
//	prefix     registrant                         rule
//	10.48550   arXiv                              any suffix
//	10.1101    bioRxiv/medRxiv, shared with       YYYY.MM.DD.NNNNNN or the older
//	           Cold Spring Harbor journals        all-digit NNNNNN, optional vN
//	10.64898   bioRxiv/medRxiv since 2025-12      as 10.1101
//	10.31219   OSF Preprints                      any suffix
//	10.31234   PsyArXiv (OSF)                     any suffix
//	10.31235   SocArXiv (OSF)                     any suffix
//	10.20944   Preprints.org                      any suffix
//	10.21203   Research Square                    any suffix
//	10.26434   ChemRxiv                           any suffix
//	10.36227   TechRxiv                           any suffix
//	10.22541   Authorea, which also hosts         au.* only
//	           non-preprint documents
//	10.2139    SSRN (Elsevier)                    ssrn.* only
var enrichPreprintDOIForms = []struct {
	prefix string
	suffix *regexp.Regexp // nil: any suffix
}{
	{enrichArXivDOIPrefix, nil},
	{"10.1101/", regexp.MustCompile(`^(\d{4}\.\d{2}\.\d{2}\.\d{6,}|\d{6,})(v\d+)?$`)},
	{"10.64898/", regexp.MustCompile(`^(\d{4}\.\d{2}\.\d{2}\.\d{6,}|\d{6,})(v\d+)?$`)},
	{"10.31219/", nil},
	{"10.31234/", nil},
	{"10.31235/", nil},
	{"10.20944/", nil},
	{"10.21203/", nil},
	{"10.26434/", nil},
	{"10.36227/", nil},
	{"10.22541/", regexp.MustCompile(`^au\.`)},
	{"10.2139/", regexp.MustCompile(`^ssrn\.`)},
}

// enrichIsPreprintDOI reports whether a DOI has a preprint form.
func enrichIsPreprintDOI(doi string) bool {
	lower := strings.ToLower(strings.TrimSpace(doi))
	for _, form := range enrichPreprintDOIForms {
		if suffix, ok := strings.CutPrefix(lower, form.prefix); ok {
			return form.suffix == nil || form.suffix.MatchString(suffix)
		}
	}
	return false
}

// enrichCandidate is one provider search hit, reduced to what the match reads.
// The first author is either a structured family name (CrossRef) or a
// single-field display name (OpenAlex, Semantic Scholar).
type enrichCandidate struct {
	DOI        string   `json:"doi"`
	Title      string   `json:"title"`
	AltTitles  []string `json:"alt_titles,omitempty"` // translations, or the title with its subtitle
	Family     string   `json:"family,omitempty"`
	AuthorName string   `json:"author_name,omitempty"`
	Year       int      `json:"year,omitempty"`
	WorkType   string   `json:"work_type,omitempty"` // canonical; "" is unknown
	RawType    string   `json:"raw_type,omitempty"`  // the provider's own label, for messages
}

// hasTitle reports whether one of the candidate's titles has the key want.
func (c enrichCandidate) hasTitle(want string, key func(string) string) bool {
	return key(c.Title) == want || slices.ContainsFunc(c.AltTitles, func(title string) bool { return key(title) == want })
}

// enrichPassing is a candidate that passed every guard. full reports that
// every guard had data on both sides and agreed: positive evidence, not just
// the absence of a disagreement.
type enrichPassing struct {
	DOI  string
	full bool
}

// enrichDOIMatch is the verdict of one provider's DOI search for one item.
type enrichDOIMatch struct {
	DOI          string // set only when this provider alone resolves the item
	Outcome      string // enrichOutcomeResolved, NotFound, Guarded or Ambiguous
	Reason       string
	CandidateDOI string
	Provider     string
	Passing      []enrichPassing
	Rejected     map[string]string // lower-case DOI -> why this provider's evidence rejected it
}

// enrichPerson is a creator name as one side supplies it.
type enrichPerson struct {
	family  string // structured family name
	display string // single-field name
}

func (p enrichPerson) label() string {
	if p.family != "" {
		return p.family
	}
	return p.display
}

// enrichItemFacts is the item side of the guards.
type enrichItemFacts struct {
	creator  enrichPerson
	year     int
	itemType string
}

func enrichItemFactsFrom(data map[string]any) enrichItemFacts {
	year, _ := strconv.Atoi(firstFourDigitYear(stringFromMap(data, "date")))
	facts := enrichItemFacts{year: year, itemType: stringFromMap(data, "itemType")}
	if creators, ok := data["creators"].([]any); ok {
		for _, c := range creators {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if last := strings.TrimSpace(stringFromMap(cm, "lastName")); last != "" {
				facts.creator = enrichPerson{family: last}
				break
			}
			if name := strings.TrimSpace(stringFromMap(cm, "name")); name != "" {
				facts.creator = enrichPerson{display: name}
				break
			}
		}
	}
	return facts
}

// enrichTitleKey normalises a title for the match rule: the title rule keeps
// only letters and digits; the guarded rule also keeps word boundaries, so
// "Re-sign" and "Resign" stay different titles.
func enrichTitleKey(title, mode string) string {
	if mode == enrichMatchTitle {
		return normalizeTitleForMatch(title)
	}
	return strings.Join(enrichTitleWords(title), " ")
}

// enrichTitleMarkupRE matches one markup tag (<i>, </sub>, <mml:mi a="b"/>),
// not a bare "<" in running text.
var enrichTitleMarkupRE = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9:._-]*(\s[^<>]*)?/?>`)

// enrichPlainTitle is the text a title stands for: providers send markup tags
// and HTML entities, and either side can hold decomposed (NFD) letters.
func enrichPlainTitle(title string) string {
	// Some providers escape the markup too: "&lt;i&gt;Drosophila&lt;/i&gt;".
	return norm.NFC.String(html.UnescapeString(enrichTitleMarkupRE.ReplaceAllString(html.UnescapeString(title), "")))
}

// enrichTitleWords splits a lowercased title on everything that is not a
// letter or digit; apostrophes join ("don't" is one word).
func enrichTitleWords(title string) []string {
	var words []string
	var b strings.Builder
	for _, r := range strings.ToLower(enrichPlainTitle(title)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b.WriteRune(r)
		case r == '\'' || r == '’':
		default:
			if b.Len() > 0 {
				words = append(words, b.String())
				b.Reset()
			}
		}
	}
	if b.Len() > 0 {
		words = append(words, b.String())
	}
	return words
}

// matchEnrichCandidates checks one provider's hits against the item. Under
// enrichMatchTitle the first exact-title hit wins, the rule before the guards
// existed. Under enrichMatchGuarded every exact-title hit must pass the
// guards; one passing DOI resolves the item, several are ambiguous, and none
// reports the first hit's failed guard. Passing and Rejected carry the detail
// that enrichDOIDecision combines across providers.
func matchEnrichCandidates(data map[string]any, provider string, candidates []enrichCandidate, mode string) enrichDOIMatch {
	result := enrichDOIMatch{Outcome: enrichOutcomeNotFound, Provider: provider}
	want := enrichTitleKey(stringFromMap(data, "title"), mode)
	// Empty-equals-empty must never count as an exact match: punctuation-only
	// titles collapse to "" and would otherwise accept any hit.
	if want == "" {
		return result
	}
	var titled []enrichCandidate
	for _, c := range candidates {
		if c.DOI == "" {
			continue
		}
		if c.hasTitle(want, func(title string) string { return enrichTitleKey(title, mode) }) {
			titled = append(titled, c)
		}
	}
	if len(titled) == 0 {
		return result
	}
	if mode == enrichMatchTitle {
		result.DOI, result.Outcome = titled[0].DOI, enrichOutcomeResolved
		result.Passing = []enrichPassing{{DOI: titled[0].DOI}}
		return result
	}
	facts := enrichItemFactsFrom(data)
	seen := map[string]bool{}
	for _, c := range titled {
		lower := strings.ToLower(c.DOI)
		reasons, full := guardEnrichCandidate(facts, c)
		if len(reasons) > 0 {
			if result.Rejected == nil {
				result.Rejected = map[string]string{}
			}
			reason := fmt.Sprintf("%s candidate %s has this title but %s", provider, c.DOI, strings.Join(reasons, "; "))
			if _, dup := result.Rejected[lower]; !dup {
				result.Rejected[lower] = reason
			}
			if result.CandidateDOI == "" {
				result.Outcome, result.CandidateDOI, result.Reason = enrichOutcomeGuarded, c.DOI, reason
			}
			continue
		}
		if !seen[lower] {
			seen[lower] = true
			result.Passing = append(result.Passing, enrichPassing{DOI: c.DOI, full: full})
		}
	}
	// A DOI one hit passed and another hit (same DOI, other metadata)
	// rejected stays rejected.
	result.Passing = slices.DeleteFunc(result.Passing, func(p enrichPassing) bool {
		_, rejected := result.Rejected[strings.ToLower(p.DOI)]
		return rejected
	})
	switch len(result.Passing) {
	case 0:
	case 1:
		result.DOI, result.Outcome, result.Reason, result.CandidateDOI = result.Passing[0].DOI, enrichOutcomeResolved, "", ""
	default:
		result.Outcome, result.CandidateDOI = enrichOutcomeAmbiguous, result.Passing[0].DOI
		result.Reason = enrichAmbiguousReason(provider, result.Passing)
	}
	return result
}

func enrichAmbiguousReason(provider string, passing []enrichPassing) string {
	dois := make([]string, 0, len(passing))
	for _, p := range passing {
		dois = append(dois, p.DOI)
	}
	return fmt.Sprintf("%s has %d works with this title that pass every check (%s); add the first creator, the date or the item type to tell them apart", provider, len(dois), strings.Join(dois, ", "))
}

// enrichDOIDecision combines the answers of several providers for one item.
// A DOI rejected by any provider's evidence is never accepted from another,
// and an ambiguous answer stays ambiguous unless a later provider names one
// of the competing DOIs with positive evidence on every guard.
type enrichDOIDecision struct {
	mode      string
	rejected  map[string]string
	competing map[string]bool
	ambiguous *enrichDOIMatch
	guarded   *enrichDOIMatch
}

func newEnrichDOIDecision(mode string) *enrichDOIDecision {
	return &enrichDOIDecision{mode: mode, rejected: map[string]string{}}
}

// consider folds one provider's match in and returns the accepted DOI, or "".
func (d *enrichDOIDecision) consider(m enrichDOIMatch) string {
	if d.mode == enrichMatchTitle {
		return m.DOI
	}
	for doi, reason := range m.Rejected {
		if _, seen := d.rejected[doi]; !seen {
			d.rejected[doi] = reason
		}
	}
	var passing []enrichPassing
	var refusedBy, refusedDOI string
	for _, p := range m.Passing {
		if reason, rejected := d.rejected[strings.ToLower(p.DOI)]; rejected {
			if refusedBy == "" {
				refusedBy, refusedDOI = reason, p.DOI
			}
			continue
		}
		passing = append(passing, p)
	}
	if d.competing != nil {
		var confirmed []enrichPassing
		for _, p := range passing {
			if d.competing[strings.ToLower(p.DOI)] && p.full {
				confirmed = append(confirmed, p)
			}
		}
		if len(confirmed) == 1 {
			return confirmed[0].DOI
		}
		return ""
	}
	switch {
	case len(passing) == 1:
		return passing[0].DOI
	case len(passing) > 1:
		d.competing = map[string]bool{}
		for _, p := range passing {
			d.competing[strings.ToLower(p.DOI)] = true
		}
		ambiguous := enrichDOIMatch{Outcome: enrichOutcomeAmbiguous, CandidateDOI: passing[0].DOI, Reason: enrichAmbiguousReason(m.Provider, passing)}
		d.ambiguous = &ambiguous
		return ""
	}
	if d.guarded == nil {
		switch {
		case refusedBy != "":
			guarded := enrichDOIMatch{Outcome: enrichOutcomeGuarded, CandidateDOI: refusedDOI, Reason: fmt.Sprintf("%s also returned %s, which an earlier check rejected: %s", m.Provider, refusedDOI, refusedBy)}
			d.guarded = &guarded
		case m.Outcome == enrichOutcomeGuarded:
			guarded := m
			d.guarded = &guarded
		}
	}
	return ""
}

// refusal is the strongest unresolved answer: ambiguous, then guarded.
func (d *enrichDOIDecision) refusal() *enrichDOIMatch {
	if d.ambiguous != nil {
		return d.ambiguous
	}
	return d.guarded
}

// guardEnrichCandidate returns why a title-matching candidate is not the
// item's work, or nil when nothing the two sides both carry disagrees. full
// reports that every guard had data on both sides.
func guardEnrichCandidate(facts enrichItemFacts, c enrichCandidate) (reasons []string, full bool) {
	typeReason, typeKnown := enrichTypeGuard(facts.itemType, c)
	if typeReason != "" {
		reasons = append(reasons, typeReason)
	}
	cand := enrichPerson{family: c.Family, display: c.AuthorName}
	nameKnown, nameAgree := enrichFamiliesAgree(facts.creator, cand)
	if nameKnown && !nameAgree {
		reasons = append(reasons, fmt.Sprintf("its first author %q is not the item's first creator %q", cand.label(), facts.creator.label()))
	}
	yearKnown := facts.year > 0 && c.Year > 0
	if yearKnown && (facts.year-c.Year > 1 || c.Year-facts.year > 1) {
		reasons = append(reasons, fmt.Sprintf("its year %d is more than one year from the item's %d", c.Year, facts.year))
	}
	return reasons, typeKnown && nameKnown && yearKnown
}

// enrichTypeGuard returns a refusal reason and whether both sides' types were
// known.
func enrichTypeGuard(itemType string, c enrichCandidate) (string, bool) {
	allowed, known := enrichItemWorkTypes[itemType]
	if !known {
		return "", false
	}
	// A DOI in a preprint form is a preprint whatever the provider says.
	workType := enrichDOIWorkType(c.DOI, c.WorkType)
	label := c.RawType
	if label == "" || workType != c.WorkType {
		label = workType
	}
	if itemType == "preprint" {
		switch workType {
		case enrichWorkPreprint:
			return "", true
		case enrichWorkJournal, enrichWorkProceedings, enrichWorkChapter, enrichWorkBook, enrichWorkPublished:
			return fmt.Sprintf("it is the published version (%s) of this preprint; a preprint keeps its own DOI, so link the published version as a related item instead", label), true
		case "":
			// A preprint takes a DOI only on positive evidence: an unknown
			// type is how a published version slips past the guard.
			return fmt.Sprintf("nothing shows it is a preprint (%s, and its DOI has no preprint-server form)", cmp.Or(label, "no type")), false
		}
		return fmt.Sprintf("its work type %s does not fit a preprint", label), true
	}
	if workType == "" || workType == enrichWorkPublished {
		return "", false
	}
	if slices.Contains(allowed, workType) {
		return "", true
	}
	if workType == enrichWorkPreprint {
		return fmt.Sprintf("it is a preprint (%s) and the item is a %s; the published version has its own DOI", label, itemType), true
	}
	return fmt.Sprintf("its work type %s does not fit item type %s", label, itemType), true
}

// enrichNameParticles are family-name particles, dropped on both sides so
// "van Beethoven" and "Beethoven" compare equal. A particle stands before the
// family name, so a name's last word is never one: Du, Le, Da and Al are
// family names there.
var enrichNameParticles = map[string]bool{
	"van": true, "von": true, "de": true, "der": true, "den": true, "del": true, "della": true,
	"di": true, "da": true, "du": true, "la": true, "le": true, "dos": true, "das": true,
	"bin": true, "ibn": true, "al": true, "el": true, "ten": true, "ter": true,
}

// enrichFoldReplacer folds letters that Unicode decomposition leaves whole.
var enrichFoldReplacer = strings.NewReplacer(
	"ø", "o", "Ø", "o", "ł", "l", "Ł", "l", "đ", "d", "Đ", "d", "ß", "ss",
	"æ", "ae", "Æ", "ae", "œ", "oe", "Œ", "oe", "ı", "i", "þ", "th", "Þ", "th",
)

// enrichNameWords returns a name's words, diacritics folded and lowercased,
// split on hyphens, spaces and punctuation, without particles.
func enrichNameWords(name string) []string {
	words := enrichAllNameWords(name)
	kept := words[:0]
	for i, word := range words {
		if i == len(words)-1 || !enrichNameParticles[word] {
			kept = append(kept, word)
		}
	}
	return kept
}

// enrichAllNameWords is enrichNameWords with the particles left in.
func enrichAllNameWords(name string) []string {
	folded := norm.NFD.String(enrichFoldReplacer.Replace(name))
	var words []string
	var b strings.Builder
	flush := func() {
		if word := b.String(); word != "" {
			words = append(words, word)
		}
		b.Reset()
	}
	for _, r := range folded {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b.WriteRune(unicode.ToLower(r))
		case r == '\'' || r == '’':
		default:
			flush()
		}
	}
	flush()
	// "Smith, Jr." and "John Smith III": providers keep the suffix elsewhere.
	if n := len(words); n > 1 && enrichNameSuffixes[words[n-1]] {
		words = words[:n-1]
	}
	return words
}

// enrichDisplaySuffixRE is a suffix at the end of a display name, where its
// comma does not follow a family name: "John Smith, Jr.".
var enrichDisplaySuffixRE = regexp.MustCompile(`(?i),?\s+(?:jr|sr|iii|iv)\.?\s*$`)

var enrichNameSuffixes = map[string]bool{"jr": true, "sr": true, "iii": true, "iv": true}

// enrichFamilyWords is a structured family name's words. A one-character
// structured family name (王, 李) is a name and counts as evidence.
func enrichFamilyWords(family string) []string {
	return enrichNameWords(family)
}

// enrichIsInitial reports whether display-name words are a lone initial.
func enrichIsInitial(words []string) bool {
	return len(words) == 1 && len([]rune(words[0])) < 2
}

// enrichIsHan reports whether a word is written in Han characters.
func enrichIsHan(word string) bool {
	for _, r := range word {
		if !unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return word != ""
}

// enrichDisplayHasFamily reports whether a single-field display name carries
// the family words: as the words before a comma ("Wang, Li"), or as its last
// words ("Li Wang"). known is false when the display name holds only an
// initial in that place. A display name written in Han characters without
// spaces ("王小明") carries the family at its start or end.
func enrichDisplayHasFamily(display string, family []string) (known, agree bool) {
	display = enrichDisplaySuffixRE.ReplaceAllString(display, "")
	if before, _, found := strings.Cut(display, ","); found {
		words := enrichNameWords(before)
		if len(words) == 0 || enrichIsInitial(words) {
			return false, false
		}
		return true, slices.Equal(words, family)
	}
	words := enrichNameWords(display)
	if len(words) == 0 {
		return false, false
	}
	if len(words) == 1 && len(family) == 1 && enrichIsHan(words[0]) && enrichIsHan(family[0]) {
		return true, strings.HasPrefix(words[0], family[0]) || strings.HasSuffix(words[0], family[0])
	}
	if len(words) < len(family) {
		return true, false
	}
	tail := words[len(words)-len(family):]
	if enrichIsInitial(tail) {
		return false, false
	}
	return true, slices.Equal(tail, family)
}

// enrichDisplayName splits a single-field name into its given words and its
// family words: the words after and before a comma, else all but the last
// word and the last word. family is nil when there is none or only an initial.
func enrichDisplayName(display string) (given, family []string) {
	display = enrichDisplaySuffixRE.ReplaceAllString(display, "")
	if before, after, found := strings.Cut(display, ","); found {
		given, family = enrichNameWords(after), enrichNameWords(before)
	} else if words := enrichNameWords(display); len(words) > 0 {
		given, family = words[:len(words)-1], words[len(words)-1:]
	}
	if len(family) == 0 || enrichIsInitial(family) {
		return nil, nil
	}
	return given, family
}

// enrichGivenCompatible reports whether two given-name lists can belong to one
// person or organisation. Spelling variants of one name count as equal
// ("Xiao-Ming"/"Xiaoming", "U.S."/"US", "JA"/"John A.", a leading "the");
// otherwise the written-out words must agree, and an initial agrees with a word
// it starts.
func enrichGivenCompatible(a, b []string) bool {
	a, b = enrichWithoutArticle(a), enrichWithoutArticle(b)
	joinedA, joinedB := strings.Join(a, ""), strings.Join(b, "")
	if joinedA == joinedB ||
		len(a) == 1 && len(b) > 1 && joinedA == enrichInitials(b) ||
		len(b) == 1 && len(a) > 1 && joinedB == enrichInitials(a) {
		return true
	}
	if fullA, fullB := enrichFullWords(a), enrichFullWords(b); len(fullA) > 0 && len(fullB) > 0 {
		a, b = fullA, fullB
	}
	for i := range min(len(a), len(b)) {
		short, long := a[i], b[i]
		if len(short) > len(long) {
			short, long = long, short
		}
		if short != long && (!enrichIsInitial([]string{short}) || !strings.HasPrefix(long, short)) {
			return false
		}
	}
	return true
}

func enrichWithoutArticle(words []string) []string {
	if len(words) > 0 && words[0] == "the" {
		return words[1:]
	}
	return words
}

func enrichInitials(words []string) string {
	var initials strings.Builder
	for _, word := range words {
		initial, _ := utf8.DecodeRuneInString(word)
		initials.WriteRune(initial)
	}
	return initials.String()
}

// enrichFullWords drops the initials from a name.
func enrichFullWords(words []string) []string {
	return slices.DeleteFunc(slices.Clone(words), func(word string) bool { return enrichIsInitial([]string{word}) })
}

// enrichAcronymStopwords are the words an organisation's acronym often skips.
var enrichAcronymStopwords = map[string]bool{"of": true, "the": true, "and": true, "for": true, "on": true, "in": true}

// enrichIsAcronymOf reports whether short is a one-word name made of the
// initials of long's words ("WHO", "World Health Organization"), with or
// without the words an acronym often skips.
func enrichIsAcronymOf(short, long string) bool {
	acronym := enrichAllNameWords(short)
	words := enrichAllNameWords(long)
	if len(acronym) != 1 || len(words) < 2 {
		return false
	}
	var all, major []rune
	for _, word := range words {
		initial := []rune(word)[0]
		all = append(all, initial)
		if !enrichAcronymStopwords[word] && !enrichNameParticles[word] {
			major = append(major, initial)
		}
	}
	return acronym[0] == string(all) || acronym[0] == string(major)
}

// enrichFamiliesAgree compares the item's first creator with a candidate's
// first author. Two structured family names compare whole; a display name is
// searched for the other side's family as its last words or the words before
// a comma. Two display names must share the family and have compatible given
// names, or one must be the other's acronym. known is false when either side
// has no usable name.
func enrichFamiliesAgree(item, cand enrichPerson) (known, agree bool) {
	switch {
	case item.family != "" && cand.family != "":
		a, b := enrichFamilyWords(item.family), enrichFamilyWords(cand.family)
		if len(a) == 0 || len(b) == 0 {
			return false, false
		}
		return true, slices.Equal(a, b)
	case item.family != "" && cand.display != "":
		family := enrichFamilyWords(item.family)
		if len(family) == 0 {
			return false, false
		}
		return enrichDisplayHasFamily(cand.display, family)
	case item.display != "" && cand.family != "":
		family := enrichFamilyWords(cand.family)
		if len(family) == 0 {
			return false, false
		}
		return enrichDisplayHasFamily(item.display, family)
	case item.display != "" && cand.display != "":
		if enrichIsAcronymOf(item.display, cand.display) || enrichIsAcronymOf(cand.display, item.display) {
			return true, true
		}
		givenA, a := enrichDisplayName(item.display)
		givenB, b := enrichDisplayName(cand.display)
		if a == nil || b == nil {
			return false, false
		}
		return true, slices.Equal(a, b) && enrichGivenCompatible(givenA, givenB)
	}
	return false, false
}

// enrichHasTitleMatch reports whether any candidate has the item's exact
// title under the looser title rule; it decides the cache lifetime of a
// search answer.
func enrichHasTitleMatch(data map[string]any, candidates []enrichCandidate) bool {
	want := normalizeTitleForMatch(stringFromMap(data, "title"))
	if want == "" {
		return false
	}
	for _, c := range candidates {
		if c.DOI != "" && c.hasTitle(want, normalizeTitleForMatch) {
			return true
		}
	}
	return false
}

// enrichDOIWorkType overrides a provider's type for a DOI in a preprint form
// (see enrichPreprintDOIForms): whatever the provider says, that work is a
// preprint.
func enrichDOIWorkType(doi, workType string) string {
	if enrichIsPreprintDOI(doi) {
		return enrichWorkPreprint
	}
	return workType
}

// crossRefWorkType maps a CrossRef work type.
func crossRefWorkType(t string) string {
	switch t {
	case "posted-content":
		return enrichWorkPreprint
	case "journal-article":
		return enrichWorkJournal
	case "proceedings-article":
		return enrichWorkProceedings
	case "book", "monograph", "edited-book", "reference-book":
		return enrichWorkBook
	case "book-chapter", "book-section", "book-part":
		return enrichWorkChapter
	case "dissertation":
		return enrichWorkDissertation
	case "report":
		return enrichWorkReport
	case "dataset":
		return enrichWorkDataset
	case "peer-review":
		return enrichWorkPeerReview
	}
	return ""
}

// openAlexWorkType prefers OpenAlex's copy of the CrossRef type; its own
// "article" covers journal and proceedings papers alike and stays unknown.
func openAlexWorkType(w openAlexWork) (canonical, label string) {
	if t := crossRefWorkType(w.TypeCrossref); t != "" {
		return t, w.TypeCrossref
	}
	switch w.Type {
	case "preprint":
		return enrichWorkPreprint, w.Type
	case "book":
		return enrichWorkBook, w.Type
	case "book-chapter":
		return enrichWorkChapter, w.Type
	case "dissertation":
		return enrichWorkDissertation, w.Type
	case "report":
		return enrichWorkReport, w.Type
	case "dataset":
		return enrichWorkDataset, w.Type
	case "peer-review":
		return enrichWorkPeerReview, w.Type
	}
	return "", w.Type
}

// semanticScholarWorkType maps Semantic Scholar publication types when they
// name one kind of work. A record with an arXiv ID and a DOI outside arXiv's
// prefix is a published version that absorbed its preprint.
func semanticScholarWorkType(p semanticScholarPaper) (canonical, label string) {
	label = strings.Join(p.PublicationTypes, ",")
	kinds := map[string]bool{}
	for _, t := range p.PublicationTypes {
		switch t {
		case "JournalArticle":
			kinds[enrichWorkJournal] = true
		case "Conference":
			kinds[enrichWorkProceedings] = true
		case "Book":
			kinds[enrichWorkBook] = true
		case "BookSection":
			kinds[enrichWorkChapter] = true
		case "Dataset":
			kinds[enrichWorkDataset] = true
		}
	}
	if len(kinds) == 1 {
		for kind := range kinds {
			return kind, label
		}
	}
	if p.ExternalIDs.ArXiv != "" && p.ExternalIDs.DOI != "" && !strings.HasPrefix(strings.ToLower(p.ExternalIDs.DOI), enrichArXivDOIPrefix) {
		return enrichWorkPublished, "published version of an arXiv preprint"
	}
	return "", label
}
