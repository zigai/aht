package history

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxRequiredAlternatives bounds the literal sets derived from a regular
// expression, so expanding character classes and alternations cannot grow
// exponentially; larger sets fall back to scanning.
const maxRequiredAlternatives = 16

// matcher finds one query term. literal is the text every match contains,
// normalized like the column it is compared with (folded unless case
// sensitive); it is empty when a regular expression has no required literal.
// alternatives replaces an empty or short literal when every match contains at
// least one of them, normalized like literal. pattern is set for regular
// expressions; word requires literal matches to sit between word boundaries.
// anyOf, when set, makes the matcher a disjunction of its members, which
// replace every other field.
type matcher struct {
	literal       string
	alternatives  []string
	pattern       *regexp.Regexp
	word          bool
	caseSensitive bool
	anyOf         []matcher
}

// compileTerms compiles the query's terms followed by one disjunction for
// each any-of group.
func compileTerms(q Query) ([]matcher, error) {
	terms, err := compileMatchers(q.Terms, q)
	if err != nil {
		return nil, err
	}

	for _, group := range q.AnyGroups {
		members, err := compileMatchers(group, q)
		if err != nil {
			return nil, err
		}

		terms = append(terms, matcher{
			literal:       "",
			alternatives:  nil,
			pattern:       nil,
			word:          q.Word,
			caseSensitive: q.CaseSensitive,
			anyOf:         members,
		})
	}

	return terms, nil
}

func compileMatchers(terms []string, q Query) ([]matcher, error) {
	matchers := make([]matcher, 0, len(terms))
	for _, term := range terms {
		m := matcher{
			literal:       term,
			alternatives:  nil,
			pattern:       nil,
			word:          q.Word,
			caseSensitive: q.CaseSensitive,
			anyOf:         nil,
		}
		if q.Regex {
			var err error
			if m, err = regexMatcher(term, q); err != nil {
				return nil, err
			}
		}

		if !q.CaseSensitive {
			m.literal = fold(m.literal)
		}

		matchers = append(matchers, m)
	}

	return matchers, nil
}

func regexMatcher(term string, q Query) (matcher, error) {
	m := matcher{
		literal:       "",
		alternatives:  nil,
		pattern:       nil,
		word:          false,
		caseSensitive: q.CaseSensitive,
		anyOf:         nil,
	}

	expression := term
	if q.Word {
		expression = `\b(?:` + term + `)\b`
	}

	if !q.CaseSensitive {
		expression = "(?i)" + expression
	}

	parsed, err := syntax.Parse(expression, syntax.Perl)
	if err != nil {
		return m, fmt.Errorf("%w: invalid regular expression %q: %w", ErrInvalidQuery, term, err)
	}

	pattern, err := regexp.Compile(expression)
	if err != nil {
		return m, fmt.Errorf("%w: invalid regular expression %q: %w", ErrInvalidQuery, term, err)
	}

	m.pattern = pattern
	m.literal = requiredLiteral(parsed, q.CaseSensitive)
	m.alternatives = preferredAlternatives(
		m.literal,
		literalSet(parsed, q.CaseSensitive),
		q.CaseSensitive,
	)

	if m.alternatives != nil {
		m.literal = ""
	}

	return m, nil
}

// requiredLiteral returns a literal contained in every match of re, preferring
// the longest one so index prefilters stay selective. Case-insensitive literals
// cannot prefilter a case-sensitive body column.
func requiredLiteral(re *syntax.Regexp, caseSensitive bool) string {
	switch re.Op {
	case syntax.OpLiteral:
		if caseSensitive && re.Flags&syntax.FoldCase != 0 {
			return ""
		}

		return string(re.Rune)
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiteral(re.Sub[0], caseSensitive)
	case syntax.OpRepeat:
		if re.Min > 0 {
			return requiredLiteral(re.Sub[0], caseSensitive)
		}
	case syntax.OpConcat:
		longest := ""
		for _, sub := range re.Sub {
			if literal := requiredLiteral(
				sub,
				caseSensitive,
			); utf8.RuneCountInString(
				literal,
			) > utf8.RuneCountInString(
				longest,
			) {
				longest = literal
			}
		}

		return longest
	case syntax.OpNoMatch,
		syntax.OpEmptyMatch,
		syntax.OpCharClass,
		syntax.OpAnyCharNotNL,
		syntax.OpAnyChar,
		syntax.OpBeginLine,
		syntax.OpEndLine,
		syntax.OpBeginText,
		syntax.OpEndText,
		syntax.OpWordBoundary,
		syntax.OpNoWordBoundary,
		syntax.OpStar,
		syntax.OpQuest,
		syntax.OpAlternate:
	}

	return ""
}

// preferredAlternatives returns the normalized literal set to use instead of a
// required literal shorter than a trigram, or nil to keep the literal.
func preferredAlternatives(literal string, set []string, caseSensitive bool) []string {
	if utf8.RuneCountInString(literal) >= trigramRunes || len(set) == 0 {
		return nil
	}

	normalized := make([]string, 0, len(set))
	for _, alternative := range set {
		if !caseSensitive {
			alternative = fold(alternative)
		}

		if alternative == "" {
			return nil
		}

		if !slices.Contains(normalized, alternative) {
			normalized = append(normalized, alternative)
		}
	}

	if shortestRunes(normalized) <= utf8.RuneCountInString(literal) {
		return nil
	}

	return normalized
}

// literalSet returns strings of which every match of re contains at least one,
// preferring the set whose shortest member is longest, or nil when no bounded
// set exists. Case-insensitive literals cannot prefilter a case-sensitive body.
func literalSet(re *syntax.Regexp, caseSensitive bool) []string {
	var best []string
	for _, candidate := range literalCandidates(re, caseSensitive) {
		if betterLiteralSet(candidate, best) {
			best = candidate
		}
	}

	return best
}

func literalCandidates(re *syntax.Regexp, caseSensitive bool) [][]string {
	var candidates [][]string

	if exact, ok := exactStrings(re, caseSensitive); ok && !slices.Contains(exact, "") {
		candidates = append(candidates, exact)
	}

	switch re.Op {
	case syntax.OpLiteral:
		if !caseSensitive || re.Flags&syntax.FoldCase == 0 {
			candidates = append(candidates, []string{string(re.Rune)})
		}
	case syntax.OpCapture, syntax.OpPlus:
		candidates = append(candidates, literalSet(re.Sub[0], caseSensitive))
	case syntax.OpRepeat:
		if re.Min > 0 {
			candidates = append(candidates, literalSet(re.Sub[0], caseSensitive))
		}
	case syntax.OpConcat:
		candidates = append(candidates, concatLiteralSets(re.Sub, caseSensitive)...)
	case syntax.OpAlternate:
		candidates = append(candidates, alternateLiteralSet(re.Sub, caseSensitive))
	case syntax.OpNoMatch,
		syntax.OpEmptyMatch,
		syntax.OpCharClass,
		syntax.OpAnyCharNotNL,
		syntax.OpAnyChar,
		syntax.OpBeginLine,
		syntax.OpEndLine,
		syntax.OpBeginText,
		syntax.OpEndText,
		syntax.OpWordBoundary,
		syntax.OpNoWordBoundary,
		syntax.OpStar,
		syntax.OpQuest:
	}

	return candidates
}

func alternateLiteralSet(branches []*syntax.Regexp, caseSensitive bool) []string {
	var union []string

	for _, branch := range branches {
		set := literalSet(branch, caseSensitive)
		if len(set) == 0 {
			return nil
		}

		for _, literal := range set {
			if !slices.Contains(union, literal) {
				union = append(union, literal)
			}
		}

		if len(union) > maxRequiredAlternatives {
			return nil
		}
	}

	return union
}

// concatLiteralSets returns the literal set of each part of a concatenation and
// the cross products of runs of consecutive parts that match finite sets.
func concatLiteralSets(parts []*syntax.Regexp, caseSensitive bool) [][]string {
	var (
		candidates [][]string
		run        []string
	)

	flush := func() {
		if len(run) > 0 && !slices.Contains(run, "") {
			candidates = append(candidates, run)
		}

		run = nil
	}

	for _, part := range parts {
		if set := literalSet(part, caseSensitive); len(set) > 0 {
			candidates = append(candidates, set)
		}

		exact, ok := exactStrings(part, caseSensitive)
		if !ok {
			flush()
			continue
		}

		if run == nil {
			run = exact
			continue
		}

		product, ok := crossProduct(run, exact)
		if !ok {
			flush()

			run = exact

			continue
		}

		run = product
	}

	flush()

	return candidates
}

// exactStrings returns every string re matches when that set is small.
func exactStrings(re *syntax.Regexp, caseSensitive bool) ([]string, bool) {
	switch re.Op {
	case syntax.OpLiteral:
		if caseSensitive && re.Flags&syntax.FoldCase != 0 {
			return nil, false
		}

		return []string{string(re.Rune)}, true
	case syntax.OpEmptyMatch:
		return []string{""}, true
	case syntax.OpCharClass:
		return classStrings(re.Rune)
	case syntax.OpCapture:
		return exactStrings(re.Sub[0], caseSensitive)
	case syntax.OpQuest:
		return exactOptional(re.Sub[0], caseSensitive)
	case syntax.OpConcat:
		return exactConcat(re.Sub, caseSensitive)
	case syntax.OpAlternate:
		return exactAlternate(re.Sub, caseSensitive)
	case syntax.OpNoMatch,
		syntax.OpAnyCharNotNL,
		syntax.OpAnyChar,
		syntax.OpBeginLine,
		syntax.OpEndLine,
		syntax.OpBeginText,
		syntax.OpEndText,
		syntax.OpWordBoundary,
		syntax.OpNoWordBoundary,
		syntax.OpStar,
		syntax.OpPlus,
		syntax.OpRepeat:
	}

	return nil, false
}

func exactOptional(re *syntax.Regexp, caseSensitive bool) ([]string, bool) {
	set, ok := exactStrings(re, caseSensitive)
	if !ok || len(set) >= maxRequiredAlternatives {
		return nil, false
	}

	if !slices.Contains(set, "") {
		set = append(slices.Clone(set), "")
	}

	return set, true
}

func exactConcat(parts []*syntax.Regexp, caseSensitive bool) ([]string, bool) {
	product := []string{""}

	for _, part := range parts {
		set, ok := exactStrings(part, caseSensitive)
		if !ok {
			return nil, false
		}

		if product, ok = crossProduct(product, set); !ok {
			return nil, false
		}
	}

	return product, true
}

func exactAlternate(branches []*syntax.Regexp, caseSensitive bool) ([]string, bool) {
	var union []string

	for _, branch := range branches {
		set, ok := exactStrings(branch, caseSensitive)
		if !ok {
			return nil, false
		}

		for _, value := range set {
			if !slices.Contains(union, value) {
				union = append(union, value)
			}
		}
	}

	return union, len(union) <= maxRequiredAlternatives
}

func classStrings(ranges []rune) ([]string, bool) {
	var members []string

	for i := 0; i+1 < len(ranges); i += 2 {
		if int(ranges[i+1]-ranges[i])+len(members) >= maxRequiredAlternatives {
			return nil, false
		}

		for r := ranges[i]; r <= ranges[i+1]; r++ {
			members = append(members, string(r))
		}
	}

	return members, len(members) > 0
}

func crossProduct(prefixes []string, suffixes []string) ([]string, bool) {
	if len(prefixes)*len(suffixes) > maxRequiredAlternatives {
		return nil, false
	}

	product := make([]string, 0, len(prefixes)*len(suffixes))
	for _, prefix := range prefixes {
		for _, suffix := range suffixes {
			if value := prefix + suffix; !slices.Contains(product, value) {
				product = append(product, value)
			}
		}
	}

	return product, true
}

// betterLiteralSet prefers the set whose shortest member is longest, then the
// smaller set.
func betterLiteralSet(candidate []string, best []string) bool {
	if len(candidate) == 0 {
		return false
	}

	if len(best) == 0 {
		return true
	}

	if shortest, current := shortestRunes(candidate), shortestRunes(best); shortest != current {
		return shortest > current
	}

	return len(candidate) < len(best)
}

func shortestRunes(set []string) int {
	shortest := -1
	for _, value := range set {
		if runes := utf8.RuneCountInString(value); shortest < 0 || runes < shortest {
			shortest = runes
		}
	}

	return shortest
}

// requiredLiterals returns the literals every match contains at least one of,
// or nil when the matcher has none.
func (m matcher) requiredLiterals() []string {
	if m.anyOf != nil {
		var union []string

		for _, member := range m.anyOf {
			literals := member.requiredLiterals()
			if len(literals) == 0 {
				return nil
			}

			for _, literal := range literals {
				if !slices.Contains(union, literal) {
					union = append(union, literal)
				}
			}
		}

		return union
	}

	if m.literal != "" {
		return []string{m.literal}
	}

	return m.alternatives
}

// verifies reports whether index candidates found through the literal still need
// this matcher's full check.
func (m matcher) verifies() bool {
	if m.anyOf != nil {
		return slices.ContainsFunc(m.anyOf, matcher.verifies)
	}

	return m.pattern != nil || m.word
}

// exactLiteral reports whether a case-sensitive containment check of the
// required literals alone decides the matcher.
func (m matcher) exactLiteral() bool {
	if m.anyOf != nil {
		return !slices.ContainsFunc(
			m.anyOf,
			func(member matcher) bool { return !member.exactLiteral() },
		)
	}

	return !m.verifies() && m.literal != ""
}

// matches reports whether body, whose normalized form is normalized, contains
// a match.
func (m matcher) matches(body string, normalized string) bool {
	_, _, ok := m.first(body, normalized)
	return ok
}

// first returns the rune offset and rune length in body of the first match;
// a disjunction reports its earliest member match.
func (m matcher) first(body string, normalized string) (int, int, bool) {
	if m.anyOf != nil {
		anchor, length, found := 0, 0, false

		for _, member := range m.anyOf {
			if offset, runes, ok := member.first(
				body,
				normalized,
			); ok &&
				(!found || offset < anchor) {
				anchor, length, found = offset, runes, true
			}
		}

		return anchor, length, found
	}

	if m.pattern != nil {
		location := m.pattern.FindStringIndex(body)
		if location == nil {
			return 0, 0, false
		}

		return utf8.RuneCountInString(
				body[:location[0]],
			), utf8.RuneCountInString(
				body[location[0]:location[1]],
			), true
	}

	offset := literalIndex(normalized, m.literal, m.word, 0)
	if offset < 0 {
		return 0, 0, false
	}

	anchor := utf8.RuneCountInString(normalized[:offset])
	if !m.caseSensitive {
		anchor = foldRuneIndex(body, anchor)
	}

	return anchor, utf8.RuneCountInString(m.literal), true
}

// literalIndex finds needle in text at or after from, honoring word boundaries.
func literalIndex(text string, needle string, word bool, from int) int {
	for from <= len(text) {
		offset := strings.Index(text[from:], needle)
		if offset < 0 {
			return -1
		}

		offset += from
		if !word || wordBoundary(text, offset, offset+len(needle)) {
			return offset
		}

		_, size := utf8.DecodeRuneInString(text[offset:])
		from = offset + max(size, 1)
	}

	return -1
}

func wordBoundary(text string, start int, end int) bool {
	if before, _ := utf8.DecodeLastRuneInString(text[:start]); start > 0 && wordRune(before) {
		return false
	}

	if after, _ := utf8.DecodeRuneInString(text[end:]); end < len(text) && wordRune(after) {
		return false
	}

	return true
}

func wordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// spans returns every match of the matchers in text as ordered, merged byte
// ranges of text.
func spans(text string, matchers []matcher) []Span {
	found := make([]Span, 0, len(matchers))
	for _, m := range matchers {
		found = append(found, m.spans(text)...)
	}

	if len(found) == 0 {
		return nil
	}

	slices.SortFunc(found, func(a, b Span) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}

		return b.End - a.End
	})

	merged := found[:1]
	for _, span := range found[1:] {
		last := &merged[len(merged)-1]
		if span.Start <= last.End {
			last.End = max(last.End, span.End)
			continue
		}

		merged = append(merged, span)
	}

	return merged
}

func (m matcher) spans(text string) []Span {
	if m.anyOf != nil {
		found := make([]Span, 0, len(m.anyOf))
		for _, member := range m.anyOf {
			found = append(found, member.spans(text)...)
		}

		return found
	}

	if m.pattern != nil {
		var found []Span

		for _, location := range m.pattern.FindAllStringIndex(text, -1) {
			if location[1] > location[0] {
				found = append(found, Span{Start: location[0], End: location[1]})
			}
		}

		return found
	}

	if m.literal == "" {
		return nil
	}

	normalized, starts := text, []int(nil)
	if !m.caseSensitive {
		normalized, starts = foldWithOffsets(text)
	}

	var found []Span

	for from := 0; ; {
		offset := literalIndex(normalized, m.literal, m.word, from)
		if offset < 0 {
			return found
		}

		end := offset + len(m.literal)
		if starts == nil {
			found = append(found, Span{Start: offset, End: end})
		} else {
			found = append(found, Span{Start: starts[offset], End: originalEnd(text, starts, end)})
		}

		from = end
	}
}
