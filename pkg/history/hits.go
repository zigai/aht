package history

import (
	"math"
	"slices"
	"strings"
)

// Relevance weights: covering the query dominates, then terms found together
// in one part, then terms found in titles, then how often parts match.
const (
	coverageWeight     = 4
	cooccurrenceWeight = 2
	titleWeight        = 1.5
	scorePrecision     = 1e4
	// frequencyBase keeps the frequency denominator positive for empty
	// conversations and below one when every message matches.
	frequencyBase = 2
)

// conversationHits counts a conversation's matching parts, which terms they
// matched, and the most terms one part matched.
type conversationHits struct {
	count int
	hits  []bool
	best  int
}

// titleHits records which terms match a conversation's titles and whether an
// exclusion does.
type titleHits struct {
	hits     []bool
	excluded bool
}

type excerptCandidate[T any] struct {
	item  T
	hits  []bool
	terms int
}

// excerptPool keeps, for each distinct set of matched terms, the earliest
// parts with that set. Excerpt selection depends only on a part's set and
// position, so later parts with a set already kept limit times can never be
// chosen.
type excerptPool[T any] struct {
	candidates []excerptCandidate[T]
	kept       map[string]int
}

func (h *conversationHits) absorb(child conversationHits) {
	h.count += child.count
	h.best = max(h.best, child.best)

	if h.hits == nil && child.hits != nil {
		h.hits = make([]bool, len(child.hits))
	}

	for i, hit := range child.hits {
		h.hits[i] = h.hits[i] || hit
	}
}

// record adds one matching part's term hits.
func (h *conversationHits) record(hits []bool, terms int) {
	if h.hits == nil {
		h.hits = make([]bool, terms)
	}

	h.count++

	matched := 0

	for i, hit := range hits {
		if hit {
			h.hits[i] = true
			matched++
		}
	}

	h.best = max(h.best, matched)
}

func (h *conversationHits) matched(term int) bool { return term < len(h.hits) && h.hits[term] }

func (t titleHits) matched(term int) bool { return term < len(t.hits) && t.hits[term] }

func (t titleHits) any() bool { return slices.Contains(t.hits, true) }

// conversationTitle joins the distinct titles a conversation carries.
func conversationTitle(c Conversation) string {
	candidates := []string{c.Title, c.CustomTitle, c.AITitle}
	titles := make([]string, 0, len(candidates))

	for _, title := range candidates {
		if title != "" && !slices.Contains(titles, title) {
			titles = append(titles, title)
		}
	}

	return strings.Join(titles, "\n")
}

// searchesTitles reports whether terms also match conversation titles: only
// searches without a role, or with every role, read titles.
func (s *queryPlan) searchesTitles() bool {
	return s.mode == scanModeSearch && (s.query.Role == "" || s.query.Role == RoleAll)
}

func (s *queryPlan) matchTitle(title string) titleHits {
	var found titleHits
	if title == "" || !s.searchesTitles() {
		return found
	}

	normalized := title
	if !s.query.CaseSensitive {
		normalized = fold(title)
	}

	for _, m := range s.exclude {
		if m.matches(title, normalized) {
			found.excluded = true
			break
		}
	}

	for i, m := range s.terms {
		if m.matches(title, normalized) {
			if found.hits == nil {
				found.hits = make([]bool, len(s.terms))
			}

			found.hits[i] = true
		}
	}

	return found
}

// partHits reports which terms match one part, and the rune offset and length
// of the earliest match.
func (s *queryPlan) partHits(body string, normalized string) ([]bool, int, int, bool) {
	hits := make([]bool, len(s.terms))
	anchor, length, matched := 0, 0, false

	for i, m := range s.terms {
		offset, runes, ok := m.first(body, normalized)
		if !ok {
			continue
		}

		hits[i] = true

		if !matched || offset < anchor {
			anchor, length = offset, runes
		}

		matched = true
	}

	if s.query.SameMessage && slices.Contains(hits, false) {
		matched = false
	}

	return hits, anchor, length, matched
}

// qualifies reports whether a conversation with these part and title hits
// satisfies the query's terms and no title exclusion.
func (s *queryPlan) qualifies(parts conversationHits, titles titleHits) bool {
	if titles.excluded {
		return false
	}

	if s.query.SameMessage {
		return parts.count > 0 || (titles.hits != nil && !slices.Contains(titles.hits, false))
	}

	for term := range s.terms {
		matched := parts.matched(term) || titles.matched(term)
		if s.query.Any && matched {
			return true
		}

		if !s.query.Any && !matched {
			return false
		}
	}

	return !s.query.Any && len(s.terms) > 0
}

// score rates a qualifying conversation for SortRelevance. Matching parts
// count logarithmically and relative to the conversation's length, so long
// sessions do not outrank focused ones by volume alone.
func (s *queryPlan) score(parts conversationHits, titles titleHits, messages int) float64 {
	terms := len(s.terms)
	distinct, titled := 0, 0

	for term := range terms {
		if parts.matched(term) || titles.matched(term) {
			distinct++
		}

		if titles.matched(term) {
			titled++
		}
	}

	cooccurrence := 0.0
	if terms > 1 && parts.best > 1 {
		cooccurrence = float64(parts.best-1) / float64(terms-1)
	}

	frequency := math.Log1p(float64(parts.count)) /
		math.Log(float64(frequencyBase+max(messages, parts.count)))
	score := coverageWeight*float64(distinct)/float64(terms) +
		cooccurrenceWeight*cooccurrence +
		titleWeight*float64(titled)/float64(terms) +
		frequency

	return math.Round(score*scorePrecision) / scorePrecision
}

func hitsKey(hits []bool) string {
	key := make([]byte, len(hits))
	for i, hit := range hits {
		key[i] = '0'
		if hit {
			key[i] = '1'
		}
	}

	return string(key)
}

func (p *excerptPool[T]) wants(hits []bool, limit int) bool {
	return p.kept[hitsKey(hits)] < limit
}

func (p *excerptPool[T]) add(hits []bool, item T) {
	if p.kept == nil {
		p.kept = map[string]int{}
	}

	p.kept[hitsKey(hits)]++

	terms := 0

	for _, hit := range hits {
		if hit {
			terms++
		}
	}

	p.candidates = append(
		p.candidates,
		excerptCandidate[T]{item: item, hits: slices.Clone(hits), terms: terms},
	)
}

// absorb appends a child's candidates after p's own, as a direct scan reads
// the child history after its parent.
func (p *excerptPool[T]) absorb(child *excerptPool[T], limit int) {
	for _, candidate := range child.candidates {
		if p.wants(candidate.hits, limit) {
			p.add(candidate.hits, candidate.item)
		}
	}
}

// pick selects up to limit excerpts: each next one covers the most terms not
// yet covered, then matches the most terms, then comes first. The choice is
// returned in conversation order, so one term keeps the first limit matches.
func (p *excerptPool[T]) pick(limit int) []T {
	if len(p.candidates) == 0 || limit <= 0 {
		return nil
	}

	covered := make([]bool, len(p.candidates[0].hits))
	chosen := make([]bool, len(p.candidates))

	var order []int

	for len(order) < limit {
		best := p.next(covered, chosen)
		if best < 0 {
			break
		}

		chosen[best] = true
		order = append(order, best)

		for term, hit := range p.candidates[best].hits {
			covered[term] = covered[term] || hit
		}
	}

	slices.Sort(order)

	items := make([]T, len(order))
	for i, position := range order {
		items[i] = p.candidates[position].item
	}

	return items
}

// next returns the unchosen candidate that covers the most uncovered terms,
// then matches the most terms, then comes first; -1 when none is left.
func (p *excerptPool[T]) next(covered []bool, chosen []bool) int {
	best, bestGain, bestTerms := -1, -1, -1

	for i, candidate := range p.candidates {
		if chosen[i] {
			continue
		}

		gain := 0

		for term, hit := range candidate.hits {
			if hit && !covered[term] {
				gain++
			}
		}

		if gain > bestGain || (gain == bestGain && candidate.terms > bestTerms) {
			best, bestGain, bestTerms = i, gain, candidate.terms
		}
	}

	return best
}
