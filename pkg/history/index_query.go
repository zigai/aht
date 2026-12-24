package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	directoryScanThreshold = 32
	// trigramRunes is the shortest text the trigram full-text index can find.
	trigramRunes = 3
)

// Conversations without an activity timestamp store sentinels that no time bound
// can satisfy.
const (
	unknownActive  = math.MinInt64
	unknownStarted = math.MaxInt64
)

// termProbeRows bounds the full-text rows counted to order terms by
// selectivity; beyond it a term only needs to rank as common.
const (
	termProbeRows         = 1 << 12
	familyPreloadLimit    = 4096
	maxDetailNoneTrigrams = 32
)

var (
	messageTable = partTable{
		name:         "parts",
		fullText:     "parts_fts",
		search:       "parts_search",
		conversation: "parts_conversation",
		isToolCalls:  false,
		detailNone:   false,
	}
	toolCallTable = partTable{
		name:         "tool_calls",
		fullText:     "tool_calls_fts",
		search:       "",
		conversation: "tool_calls_conversation",
		isToolCalls:  true,
		detailNone:   true,
	}
)

type indexQueries struct {
	conversations *indexStatement
	parts         *indexStatement
}

// indexedMatches plans one conversation's matches: the number of distinct
// matching parts, which terms matched, and the parts excerpts may come from.
type indexedMatches struct {
	conversationHits

	excerpts excerptPool[int64]
}

// groupFile is one indexed history of a parent history and its children;
// changed means this search stored it.
type groupFile struct {
	file    indexedFile
	changed bool
}

type indexedConversation struct {
	id           int64
	conversation Conversation
}

// foundConversation collects the matching parts of one conversation and the
// terms each part matched.
type foundConversation struct {
	file  int64
	parts map[int64][]bool
}

type foundTitle struct {
	file   int64
	titles titleHits
}

// historyFamilies maps each indexed history to the history its conversations
// fold into, so a plan never judges a child apart from its parent. It is
// resolved from the index only for the histories a plan reaches.
type historyFamilies struct {
	family  map[int64]int64
	members map[int64][]int64
	all     bool
}

// partTable is a stored table of searchable parts and its full-text index.
// search forces the index that keeps trigram candidate joins in id order;
// conversation orders a conversation's parts by stored size.
type partTable struct {
	name         string
	fullText     string
	search       string
	conversation string
	isToolCalls  bool
	detailNone   bool
}

// prepareQuery computes the candidate conversations once per search. It reads the
// committed index in autocommit: each changed file is refreshed and committed
// before the matches of that file are read.
func (index *historyIndex) prepareQuery(ctx context.Context, s *queryPlan) (err error) {
	if index.queries != nil {
		return nil
	}

	if index.unavailable != nil {
		return index.unavailable
	}

	index.candidates = map[int64]bool{}
	index.plans = map[int64]*indexedMatches{}
	index.excluded = map[int64]bool{}
	index.titles = map[int64]titleHits{}
	index.initSnapshotMaps(s)

	index.toolHits = map[int64]toolHits{}
	if err := index.findToolHits(ctx, s, nil); err != nil {
		return err
	}

	switch s.mode {
	case scanModeSearch:
		if err := index.findParts(ctx, s, nil); err != nil {
			return err
		}
	case scanModeList:
		if err := index.prefetchConversations(ctx, s); err != nil {
			return err
		}
	case scanModeRefresh:
	}

	index.queries = new(indexQueries)

	defer func() {
		if err != nil {
			err = errors.Join(err, index.queries.close())
			index.queries = nil
		}
	}()

	index.queries.conversations, err = index.conn.PrepareContext(
		ctx,
		"SELECT id,metadata FROM conversations WHERE file_id=? ORDER BY id",
	)
	if err != nil {
		return index.failure(fmt.Errorf("prepare indexed conversations: %w", err))
	}

	index.queries.parts, err = index.conn.PrepareContext(
		ctx,
		"SELECT p.id,p.role,p.body,p.message_id,p.line,p.timestamp,f.path FROM parts p "+
			"JOIN conversations c ON c.id=p.conversation_id JOIN files f ON f.id=c.file_id "+
			"WHERE p.id IN (SELECT value FROM json_each(?1)) UNION ALL "+
			"SELECT p.id,'"+string(RoleToolCall)+"',p.body,p.message_id,p.line,p.timestamp,f.path "+
			"FROM tool_calls p JOIN conversations c ON c.id=p.conversation_id "+
			"JOIN files f ON f.id=c.file_id WHERE p.id IN (SELECT value FROM json_each(?1))",
	)
	if err != nil {
		return index.failure(fmt.Errorf("prepare indexed text: %w", err))
	}

	return nil
}

// findParts plans every conversation with a part or title matching a term and
// records conversations with excluded text. Nil files plans the whole index;
// otherwise only those histories, which must include whole families.
func (index *historyIndex) findParts(ctx context.Context, s *queryPlan, files []int64) error {
	titles, err := index.findTitles(ctx, s, files)
	if err != nil {
		return err
	}

	found := map[int64]*foundConversation{}

	var families *historyFamilies
	if files == nil {
		families = index.planFamilies()
	}

	if s.query.SameMessage {
		all := make([]bool, len(s.terms))
		for term := range all {
			all[term] = true
		}

		err = index.eachPart(ctx, s, s.terms, files, func(file, conversation, part int64) {
			addFound(found, file, conversation, part, all)
		})
	} else {
		err = index.findTermParts(ctx, s, files, families, titles, found)
	}

	if err != nil {
		return err
	}

	if err := index.findExcluded(ctx, s, files, families, titles, found); err != nil {
		return err
	}

	if families != nil {
		if err := index.resolveFamilies(ctx, families, foundFiles(titles, found)); err != nil {
			return err
		}
	}

	index.recordPlannedMatches(s, titles, found)

	return nil
}

func (index *historyIndex) initSnapshotMaps(s *queryPlan) {
	index.convFile = nil
	index.convSortKey = nil

	if !index.snapshot || s.mode != scanModeSearch {
		return
	}

	index.convFile = map[int64]int64{}
	if newSnapshotTopTracker(s) != nil {
		index.convSortKey = map[int64]int64{}
	}
}

func (index *historyIndex) recordPlannedMatches(
	s *queryPlan,
	titles map[int64]foundTitle,
	found map[int64]*foundConversation,
) {
	for conversation, title := range titles {
		index.titles[conversation] = title.titles
		if !title.titles.any() {
			continue
		}

		index.candidates[title.file] = true
		if index.convFile != nil {
			index.convFile[conversation] = title.file
		}
	}

	for conversation, matched := range found {
		index.candidates[matched.file] = true
		index.plans[conversation] = newIndexedMatches(matched, len(s.terms), s.query.Excerpts)

		if index.convFile != nil {
			index.convFile[conversation] = matched.file
		}
	}
}

func addFound(
	found map[int64]*foundConversation,
	file int64,
	conversation int64,
	part int64,
	hits []bool,
) {
	matched := found[conversation]
	if matched == nil {
		matched = &foundConversation{file: file, parts: map[int64][]bool{}}
		found[conversation] = matched
	}

	current := matched.parts[part]
	if current == nil {
		current = make([]bool, len(hits))
		matched.parts[part] = current
	}

	for term, hit := range hits {
		current[term] = current[term] || hit
	}
}

func newIndexedMatches(matched *foundConversation, terms int, excerpts int) *indexedMatches {
	plan := &indexedMatches{
		count:    0,
		hits:     nil,
		best:     0,
		excerpts: excerptPool[int64]{candidates: nil, kept: nil},
	}

	parts := make([]int64, 0, len(matched.parts))
	for part := range matched.parts {
		parts = append(parts, part)
	}

	slices.Sort(parts)

	for _, part := range parts {
		hits := matched.parts[part]
		plan.record(hits, terms)

		if plan.excerpts.wants(hits, excerpts) {
			plan.excerpts.add(hits, part)
		}
	}

	return plan
}

// findTermParts finds the parts matching each term. When every term is
// required across the whole index, the most selective term runs first and
// later terms read only families that can still match every term.
func (index *historyIndex) findTermParts(
	ctx context.Context,
	s *queryPlan,
	files []int64,
	families *historyFamilies,
	titles map[int64]foundTitle,
	found map[int64]*foundConversation,
) error {
	// Grouped subagents may match terms in other families than their parents.
	narrows := families != nil && !s.query.Any && !s.query.GroupSubagents && len(s.terms) > 1

	order, err := index.termOrder(ctx, s, narrows)
	if err != nil {
		return err
	}

	scope := files

	var alive map[int64]bool

	for position, term := range order {
		hits := make([]bool, len(s.terms))
		hits[term] = true

		if err := index.eachPart(
			ctx,
			s,
			[]matcher{s.terms[term]},
			scope,
			func(file, conversation, part int64) {
				addFound(found, file, conversation, part, hits)
			},
		); err != nil {
			return err
		}

		if !narrows || position == len(order)-1 {
			continue
		}

		if err := index.resolveFamilies(ctx, families, foundFiles(titles, found)); err != nil {
			return err
		}

		alive = families.withTerm(term, alive, titles, found)
		scope = families.files(alive)

		if len(alive) == 0 {
			break
		}
	}

	return nil
}

// termOrder runs terms with fewer full-text candidates first when later terms
// can be narrowed; terms the full-text index cannot find run last.
func (index *historyIndex) termOrder(
	ctx context.Context,
	s *queryPlan,
	narrows bool,
) ([]int, error) {
	order := make([]int, len(s.terms))
	for term := range order {
		order[term] = term
	}

	if !narrows {
		return order, nil
	}

	costs := make([]int64, len(s.terms))

	for term, m := range s.terms {
		for _, table := range s.partTables() {
			expression := s.ftsExpression(table, m)
			if expression == "" {
				costs[term] = math.MaxInt64
				break
			}

			var cost int64
			if err := index.conn.queryRow("SELECT count(*) FROM (SELECT rowid FROM "+table.fullText+
				" WHERE "+table.fullText+" MATCH ? LIMIT ?)", expression, termProbeRows).
				Scan(ctx, &cost); err != nil {
				return nil, index.failure(fmt.Errorf("measure indexed term: %w", err))
			}

			costs[term] += cost
		}
	}

	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(costs[a], costs[b]) })

	return order, nil
}

// findExcluded records conversations with excluded text, reading only the
// families of candidate conversations when the whole index is planned.
func (index *historyIndex) findExcluded(
	ctx context.Context,
	s *queryPlan,
	files []int64,
	families *historyFamilies,
	titles map[int64]foundTitle,
	found map[int64]*foundConversation,
) error {
	if len(s.exclude) == 0 {
		return nil
	}

	scope := files

	// Grouped subagents fold into parents whose own histories need not match,
	// so their exclusions are found across the whole selection.
	if families != nil && !s.query.GroupSubagents {
		if err := index.resolveFamilies(ctx, families, foundFiles(titles, found)); err != nil {
			return err
		}

		candidates := map[int64]bool{}

		for _, matched := range found {
			candidates[families.of(matched.file)] = true
		}

		for _, title := range titles {
			if title.titles.any() {
				candidates[families.of(title.file)] = true
			}
		}

		scope = families.files(candidates)
	}

	for _, m := range s.exclude {
		if err := index.eachPart(
			ctx,
			s,
			[]matcher{m},
			scope,
			func(_, conversation, _ int64) { index.excluded[conversation] = true },
		); err != nil {
			return err
		}
	}

	return nil
}

// findTitles matches the titles of the selected conversations.
func (index *historyIndex) findTitles(
	ctx context.Context,
	s *queryPlan,
	files []int64,
) (_ map[int64]foundTitle, err error) {
	titles := map[int64]foundTitle{}
	if !s.searchesTitles() || (files != nil && len(files) == 0) {
		return titles, nil
	}

	trackSort := index.convSortKey != nil
	query, args := index.titleQuery(s, files, trackSort)

	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, index.failure(fmt.Errorf("find indexed titles: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		conversation, file, title, sortKey, scanErr := scanTitleRow(rows.Scan, trackSort)
		if scanErr != nil {
			return nil, fmt.Errorf("read indexed title: %w", scanErr)
		}

		if matched := s.matchTitle(title); matched.any() || matched.excluded {
			titles[conversation] = foundTitle{file: file, titles: matched}
			if trackSort {
				index.convSortKey[conversation] = sortKey
			}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan indexed titles: %w", err)
	}

	return titles, nil
}

func (index *historyIndex) titleQuery(
	s *queryPlan,
	files []int64,
	trackSort bool,
) (string, []any) {
	predicate, args := index.selectionSQL(s.query.Filter)
	predicate, args = scopeSQL(predicate, args, files)

	from := "conversations c"
	if expression := s.titleFTS(); expression != "" {
		from = "(SELECT rowid AS id FROM titles_fts WHERE titles_fts MATCH ?) t " +
			"CROSS JOIN conversations c ON c.id=t.id"

		args = append([]any{expression}, args...)
	}

	columns := "c.id,c.file_id,c.title"
	if trackSort {
		columns += "," + snapshotOrderExpr(s.query.Sort)
	}

	query := "SELECT " + columns + " FROM " + from + " JOIN files f ON f.id=c.file_id " +
		"WHERE (" + predicate + ") AND c.title<>''"

	return query, args
}

// planFamilies returns the families of the index-wide plan, resolved as the
// plan reaches their histories.
func (index *historyIndex) planFamilies() *historyFamilies {
	if index.families == nil {
		index.families = &historyFamilies{
			family:  map[int64]int64{},
			members: map[int64][]int64{},
			all:     false,
		}
	}

	return index.families
}

// resolveFamilies groups the given histories, and every other history of
// their families, under the selected parent history their conversations fold
// into, as directory walks group them.
func (index *historyIndex) resolveFamilies(
	ctx context.Context,
	families *historyFamilies,
	files []int64,
) error {
	if families.all || len(files) == 0 {
		return nil
	}

	if len(families.family) == 0 && len(families.members) == 0 {
		loaded, err := index.preloadFamilies(ctx, families)
		if err != nil {
			return err
		}

		if loaded {
			return nil
		}
	}

	unknown := families.unknown(files)
	if len(unknown) == 0 {
		return nil
	}

	owners, err := index.fileOwners(ctx, unknown)
	if err != nil {
		return err
	}

	newOwners := families.newOwners(owners)

	children, err := index.ownedChildren(ctx, newOwners)
	if err != nil {
		return err
	}

	families.add(owners, newOwners, children)

	return nil
}

func scanTitleRow(
	scan func(...any) error,
	trackSort bool,
) (int64, int64, string, int64, error) {
	var (
		conversation, file, sortKey int64
		title                       string
	)
	if trackSort {
		err := scan(&conversation, &file, &title, &sortKey)
		return conversation, file, title, sortKey, err
	}

	err := scan(&conversation, &file, &title)

	return conversation, file, title, 0, err
}

func (index *historyIndex) preloadFamilies(
	ctx context.Context,
	families *historyFamilies,
) (_ bool, err error) {
	rows, err := index.conn.QueryContext(
		ctx,
		"SELECT c.id,c.harness,c.path,p.id,p.path FROM files c INDEXED BY files_parent "+
			"JOIN files p ON p.harness=c.harness AND p.path=c.parent_path "+
			"WHERE c.parent_path<>'' LIMIT ?",
		familyPreloadLimit+1,
	)
	if err != nil {
		return false, index.failure(fmt.Errorf("group indexed histories: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	var (
		edges [][2]int64
		count int
	)

	for rows.Next() {
		count++
		if count > familyPreloadLimit {
			return false, nil
		}

		var (
			childID, parentID         int64
			harness, childPath, pPath string
		)
		if err := rows.Scan(&childID, &harness, &childPath, &parentID, &pPath); err != nil {
			return false, fmt.Errorf("read indexed history group: %w", err)
		}

		if childID == parentID ||
			!inSources(index.sources, harness, childPath) ||
			!inSources(index.sources, harness, pPath) {
			continue
		}

		edges = append(edges, [2]int64{childID, parentID})
	}

	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("scan indexed history groups: %w", err)
	}

	applyFamilyEdges(families, edges)

	return true, nil
}

func applyFamilyEdges(families *historyFamilies, edges [][2]int64) {
	for _, edge := range edges {
		child, parent := edge[0], edge[1]

		families.family[child] = parent
		if _, exists := families.members[parent]; !exists {
			families.family[parent] = parent
			families.members[parent] = []int64{parent}
		}

		families.members[parent] = append(families.members[parent], child)
	}

	families.all = true
}

func inSources(sources []Source, harness string, path string) bool {
	if sources == nil {
		return true
	}

	for _, source := range sources {
		if string(source.Harness) != harness {
			continue
		}

		if path == source.Path {
			return true
		}

		prefix, upper := subtreeBounds(source.Path)
		if path >= prefix && path < upper {
			return true
		}
	}

	return false
}

// unknown lists the histories whose family is not resolved yet.
func (families *historyFamilies) unknown(files []int64) []int64 {
	var unknown []int64

	seen := make(map[int64]struct{}, len(files))

	for _, file := range files {
		if _, ok := families.family[file]; ok {
			continue
		}

		if _, dup := seen[file]; dup {
			continue
		}

		seen[file] = struct{}{}
		unknown = append(unknown, file)
	}

	return unknown
}

// newOwners lists the owners of the history and owner pairs that own no
// resolved family yet.
func (families *historyFamilies) newOwners(owners [][2]int64) []int64 {
	var found []int64

	seen := make(map[int64]struct{}, len(owners))

	for _, pair := range owners {
		if _, ok := families.members[pair[1]]; ok {
			continue
		}

		if _, dup := seen[pair[1]]; dup {
			continue
		}

		seen[pair[1]] = struct{}{}
		found = append(found, pair[1])
	}

	return found
}

// add records the families of newOwners with the children paired with them,
// and the owner of every history in owners.
func (families *historyFamilies) add(owners [][2]int64, newOwners []int64, children [][2]int64) {
	for _, owner := range newOwners {
		families.family[owner] = owner
		families.members[owner] = []int64{owner}
	}

	for _, pair := range children {
		if pair[0] != pair[1] {
			families.family[pair[0]] = pair[1]
			families.members[pair[1]] = append(families.members[pair[1]], pair[0])
		}
	}

	for _, pair := range owners {
		if _, ok := families.family[pair[0]]; !ok {
			families.family[pair[0]] = pair[1]
		}
	}
}

// fileOwners pairs each history with the selected parent history it folds
// into, or with itself.
func (index *historyIndex) fileOwners(ctx context.Context, files []int64) ([][2]int64, error) {
	scope, args := sourceSQL(index.sources, "p")

	return index.filePairs(
		ctx,
		"SELECT f.id,coalesce(p.id,f.id) FROM files f LEFT JOIN files p ON f.parent_path<>'' AND "+
			"p.harness=f.harness AND p.path=f.parent_path AND "+scope+
			" WHERE f.id IN (SELECT value FROM json_each(?))",
		append(args, idList(files))...,
	)
}

// ownedChildren pairs each selected child history of the owners with its
// owner.
func (index *historyIndex) ownedChildren(ctx context.Context, owners []int64) ([][2]int64, error) {
	scope, args := sourceSQL(index.sources, "c")

	return index.filePairs(
		ctx,
		"SELECT c.id,o.id FROM json_each(?) j CROSS JOIN files o ON o.id=j.value CROSS JOIN "+
			"files c INDEXED BY files_parent ON c.harness=o.harness AND c.parent_path=o.path "+
			"WHERE c.parent_path<>'' AND "+scope,
		append([]any{idList(owners)}, args...)...,
	)
}

// filePairs reads rows of two history ids.
func (index *historyIndex) filePairs(
	ctx context.Context,
	query string,
	args ...any,
) (_ [][2]int64, err error) {
	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, index.failure(fmt.Errorf("group indexed histories: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	var pairs [][2]int64

	for rows.Next() {
		var pair [2]int64
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, fmt.Errorf("read indexed history group: %w", err)
		}

		pairs = append(pairs, pair)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan indexed history groups: %w", err)
	}

	return pairs, nil
}

// foundFiles lists the histories of found conversations and matched titles.
func foundFiles(titles map[int64]foundTitle, found map[int64]*foundConversation) []int64 {
	files := make([]int64, 0, len(found)+len(titles))
	for _, matched := range found {
		files = append(files, matched.file)
	}

	for _, title := range titles {
		files = append(files, title.file)
	}

	return files
}

func idList(ids []int64) string {
	if len(ids) == 0 {
		return "[]"
	}

	encoded, err := json.Marshal(ids)
	if err != nil {
		panic(err)
	}

	return string(encoded)
}

func (families *historyFamilies) of(file int64) int64 {
	if owner, ok := families.family[file]; ok {
		return owner
	}

	return file
}

// files lists every history of the families.
func (families *historyFamilies) files(selected map[int64]bool) []int64 {
	files := make([]int64, 0, len(selected))

	for owner := range selected {
		if members, ok := families.members[owner]; ok {
			files = append(files, members...)
		} else {
			files = append(files, owner)
		}
	}

	slices.Sort(files)

	return files
}

// withTerm keeps the families of alive, or every family when alive is nil,
// that match term through a part or a title, and drops the found
// conversations of every other family: none of them can match every term.
func (families *historyFamilies) withTerm(
	term int,
	alive map[int64]bool,
	titles map[int64]foundTitle,
	found map[int64]*foundConversation,
) map[int64]bool {
	matching := map[int64]bool{}

	for _, matched := range found {
		for _, hits := range matched.parts {
			if hits[term] {
				matching[families.of(matched.file)] = true
				break
			}
		}
	}

	for _, title := range titles {
		if title.titles.matched(term) {
			matching[families.of(title.file)] = true
		}
	}

	if alive != nil {
		for family := range matching {
			if !alive[family] {
				delete(matching, family)
			}
		}
	}

	for conversation, matched := range found {
		if !matching[families.of(matched.file)] {
			delete(found, conversation)
		}
	}

	return matching
}

func (index *historyIndex) eachPart(
	ctx context.Context,
	s *queryPlan,
	terms []matcher,
	files []int64,
	visit func(file, conversation, part int64),
) error {
	if files != nil && len(files) == 0 {
		return nil
	}

	for _, table := range s.partTables() {
		if err := index.eachTablePart(ctx, s, table, terms, files, visit); err != nil {
			return err
		}
	}

	return nil
}

func (index *historyIndex) eachTablePart(
	ctx context.Context,
	s *queryPlan,
	table partTable,
	terms []matcher,
	files []int64,
	visit func(file, conversation, part int64),
) (err error) {
	query, args, verify, err := index.partQuery(ctx, s, table, terms, files)
	if err != nil {
		return err
	}

	trackSort := index.convSortKey != nil
	if trackSort {
		query = strings.Replace(
			query,
			"SELECT c.file_id,c.id,p.id",
			"SELECT c.file_id,c.id,p.id,"+snapshotOrderExpr(s.query.Sort),
			1,
		)
	}

	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return index.failure(fmt.Errorf("find indexed candidates: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var (
			file, conversation, part, sortKey int64
			body                              string
		)

		targets := []any{&file, &conversation, &part}
		if trackSort {
			targets = append(targets, &sortKey)
		}

		if verify {
			targets = append(targets, &body)
		}

		if err = rows.Scan(targets...); err != nil {
			return fmt.Errorf("read indexed candidate: %w", err)
		}

		if verify && !matchesEvery(terms, body, s.query.CaseSensitive) {
			continue
		}

		if trackSort {
			index.convSortKey[conversation] = sortKey
		}

		visit(file, conversation, part)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("scan indexed candidates: %w", err)
	}

	return nil
}

func matchesEvery(terms []matcher, body string, caseSensitive bool) bool {
	if caseSensitive {
		return matchesAllNormalized(terms, body, body)
	}

	var (
		normalized   string
		hasFolded    bool
		checkedASCII bool
		bodyIsASCII  bool
	)

	for _, m := range terms {
		if fastHit, decided := matchPlainASCII(m, body, &checkedASCII, &bodyIsASCII); decided {
			if !fastHit {
				return false
			}

			continue
		}

		if !hasFolded {
			normalized = fold(body)
			hasFolded = true
		}

		if !m.matches(body, normalized) {
			return false
		}
	}

	return true
}

func matchesAllNormalized(terms []matcher, body string, normalized string) bool {
	for _, m := range terms {
		if !m.matches(body, normalized) {
			return false
		}
	}

	return true
}

func matchPlainASCII(m matcher, body string, checked *bool, ascii *bool) (bool, bool) {
	if m.pattern != nil || m.word || m.anyOf != nil || m.literal == "" ||
		!isASCIIString(m.literal) {
		return false, false
	}

	if containsASCIIFold(body, m.literal) {
		return true, true
	}

	if !*checked {
		*ascii = isASCIIString(body)
		*checked = true
	}

	if *ascii {
		return false, true
	}

	return false, false
}

// partQuery selects the parts matching every term. Terms the full-text index
// can find narrow the parts together; the rest are verified in Go.
func (index *historyIndex) partQuery(
	ctx context.Context,
	s *queryPlan,
	table partTable,
	terms []matcher,
	files []int64,
) (string, []any, bool, error) {
	predicate, args := index.candidatePredicate(s, table, files)

	expressions := make([]string, 0, len(terms))
	for _, m := range terms {
		if expression := s.ftsExpression(table, m); expression != "" {
			expressions = append(expressions, expression)
		}
	}

	expression := joinFTS(expressions)

	trigrams := expression != ""
	if trigrams {
		literal, err := index.preferLiteral(
			ctx,
			table,
			predicate,
			args,
			expression,
			len(s.query.Dirs) > 0 || files != nil,
		)
		if err != nil {
			return "", nil, false, err
		}

		trigrams = !literal
	}

	verify := slices.ContainsFunc(
		terms,
		func(m matcher) bool { return !s.exactInSQL(table, m, trigrams) },
	)

	columns := "c.file_id,c.id,p.id"
	if verify {
		columns += ",p.body"
	}

	query := "SELECT " + columns + " FROM conversations c JOIN files f ON f.id=c.file_id " +
		table.join(
			trigrams,
			s.query.CaseSensitive,
		) + " ON p.conversation_id=c.id WHERE " + predicate
	if trigrams {
		query += " AND p.id IN (SELECT rowid FROM " + table.fullText + " WHERE " + table.fullText +
			" MATCH ?)"

		args = append(args, expression)
	}

	if s.query.CaseSensitive {
		filter, literals := instrSQL(terms)
		query += filter

		args = append(args, literals...)
	}

	return query, args, verify, nil
}

// instrSQL requires one of each term's literals in the original body.
func instrSQL(terms []matcher) (string, []any) {
	var (
		filter strings.Builder
		args   []any
	)

	for _, m := range terms {
		literals := m.requiredLiterals()
		if len(literals) == 0 {
			continue
		}

		filter.WriteString(" AND (" + strings.TrimSuffix(
			strings.Repeat("instr(p.body,?)>0 OR ", len(literals)),
			" OR ",
		) + ")")

		for _, literal := range literals {
			args = append(args, literal)
		}
	}

	return filter.String(), args
}

// partTables lists the tables holding the parts the query reads: message
// parts, tool calls, or both.
func (s *queryPlan) partTables() []partTable {
	var tables []partTable
	if s.query.Role != RoleToolCall {
		tables = append(tables, messageTable)
	}

	if s.query.acceptsRole(RoleToolCall) {
		tables = append(tables, toolCallTable)
	}

	return tables
}

// ftsExpression is the full-text query every part of table matching m
// satisfies, or empty when the full-text index cannot narrow m: a literal
// shorter than a trigram, or a role whose parts the full-text index does not
// hold.
func (s *queryPlan) ftsExpression(table partTable, m matcher) string {
	if !table.isToolCalls && (s.query.Role == RoleContext || s.query.Role == RoleAll) {
		return ""
	}

	return literalFTS(m, table.detailNone)
}

// titleFTS is the full-text query every title matching a term or an
// exclusion satisfies, or empty when some term or exclusion cannot narrow it.
func (s *queryPlan) titleFTS() string {
	matchers := slices.Concat(s.terms, s.exclude)
	expressions := make([]string, 0, len(matchers))

	for _, m := range matchers {
		expression := literalFTS(m, false)
		if expression == "" {
			return ""
		}

		expressions = append(expressions, "("+expression+")")
	}

	return strings.Join(expressions, " OR ")
}

// literalFTS is the full-text query of folded text that every text matching
// m satisfies, or empty when a required literal is shorter than a trigram.
func literalFTS(m matcher, detailNone bool) string {
	literals := m.requiredLiterals()
	if len(literals) == 0 {
		return ""
	}

	phrases := make([]string, 0, len(literals))
	for _, literal := range literals {
		folded := fold(literal)

		var phrase string
		if detailNone {
			phrase = trigramConjunction(folded)
		} else {
			phrase = trigramPhrase(folded)
		}

		if phrase == "" {
			return ""
		}

		if len(literals) > 1 && strings.Contains(phrase, " AND ") {
			phrase = "(" + phrase + ")"
		}

		phrases = append(phrases, phrase)
	}

	return strings.Join(phrases, " OR ")
}

func joinFTS(expressions []string) string {
	if len(expressions) == 1 {
		return expressions[0]
	}

	grouped := make([]string, len(expressions))
	for i, expression := range expressions {
		grouped[i] = "(" + expression + ")"
	}

	return strings.Join(grouped, " AND ")
}

// exactInSQL reports whether the query's SQL alone decides m: a quoted trigram
// phrase matches the exact folded substring, and instr the exact case-sensitive
// literal. Regular expressions and word boundaries are checked in Go. A
// detail=none full-text index cannot check trigram order, so only single-trigram
// literals are exact without verifying body text in Go.
func (s *queryPlan) exactInSQL(table partTable, m matcher, trigrams bool) bool {
	if m.verifies() {
		return false
	}

	if s.query.CaseSensitive {
		return m.exactLiteral()
	}

	if !trigrams || s.ftsExpression(table, m) == "" {
		return false
	}

	if table.detailNone {
		for _, literal := range m.requiredLiterals() {
			if utf8.RuneCountInString(fold(literal)) != trigramRunes {
				return false
			}
		}
	}

	return true
}

// candidatePredicate selects the conversations a part query may read.
// A quoted trigram phrase matches the exact Go-normalized substring. Literal
// scans normalize the stored body in Go, preserving Unicode folding without a
// second text copy. Case-sensitive literals use the original body; regular
// expressions and word boundaries are checked in Go, which also builds excerpts.
func (index *historyIndex) candidatePredicate(
	s *queryPlan,
	table partTable,
	files []int64,
) (string, []any) {
	predicate, args := index.selectionSQL(s.query.Filter)
	if !table.isToolCalls {
		predicate, args = s.query.rolePredicate(predicate, args)
	}

	// A selected literal scan avoids enumerating common trigrams across the
	// whole index. Indexed text lengths account for oversized message bodies;
	// CROSS JOIN keeps metadata selection ahead of reading those bodies.
	return scopeSQL(predicate, args, files)
}

// scopeSQL restricts a conversation predicate to the given histories; nil
// files leaves it unrestricted.
func scopeSQL(predicate string, args []any, files []int64) (string, []any) {
	if files == nil {
		return predicate, args
	}

	scope, err := json.Marshal(files)
	if err != nil {
		panic(err)
	}

	return "(" + predicate + ") AND c.file_id IN (SELECT value FROM json_each(?))",
		append(args, string(scope))
}

func (table partTable) join(trigrams bool, caseSensitive bool) string {
	if !trigrams {
		return "CROSS JOIN " + table.name + " p"
	}

	if caseSensitive || table.search == "" {
		return "JOIN " + table.name + " p"
	}

	return "JOIN " + table.name + " p INDEXED BY " + table.search
}

// selectionSQL narrows candidates by the stored metadata columns. Bounds use
// whole seconds and never reject a conversation that accepts would keep;
// accepts remains the authority for every filter. Child histories are judged
// by their parent's metadata, so only the source and harness narrow them.
func (index *historyIndex) selectionSQL(f Filter) (string, []any) {
	return index.metadataSQL(f, true)
}

// listSelectionSQL selects conversations by their own metadata; listings read
// the parents of selected child histories separately.
func (index *historyIndex) listSelectionSQL(f Filter) (string, []any) {
	return index.metadataSQL(f, false)
}

func (index *historyIndex) metadataSQL(f Filter, children bool) (string, []any) {
	metadata, metadataArgs := f.selectionSQL()

	filter := index.sourceFilter
	args := append([]any{}, index.sourceArgs...)

	if len(f.Harnesses) > 0 {
		filter += " AND f.harness IN (" + strings.TrimSuffix(
			strings.Repeat("?,", len(f.Harnesses)),
			",",
		) + ")"
		for _, id := range f.Harnesses {
			args = append(args, string(id))
		}
	}

	switch {
	case metadata == "1":
	case children:
		filter += " AND (f.parent_path<>'' OR (" + metadata + "))"

		args = append(args, metadataArgs...)
	default:
		filter += " AND (" + metadata + ")"

		args = append(args, metadataArgs...)
	}

	return filter, args
}

func trigramPhrase(text string) string {
	if utf8.RuneCountInString(text) < trigramRunes || strings.ContainsRune(text, 0) ||
		!utf8.ValidString(text) {
		return ""
	}

	return `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
}

func trigramConjunction(text string) string {
	if strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return ""
	}

	runes := []rune(text)

	total := len(runes) - trigramRunes + 1
	if total <= 0 {
		return ""
	}

	if total == 1 {
		return `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
	}

	seen := make(map[string]struct{}, min(total, maxDetailNoneTrigrams))
	parts := make([]string, 0, min(total, maxDetailNoneTrigrams))
	add := func(start int) {
		tri := string(runes[start : start+trigramRunes])
		if _, dup := seen[tri]; dup {
			return
		}

		seen[tri] = struct{}{}
		parts = append(parts, `"`+strings.ReplaceAll(tri, `"`, `""`)+`"`)
	}

	if total <= maxDetailNoneTrigrams {
		for i := range total {
			add(i)
		}
	} else {
		for k := range maxDetailNoneTrigrams {
			i := k * (total - 1) / (maxDetailNoneTrigrams - 1)
			add(i)
		}
	}

	return strings.Join(parts, " AND ")
}

func (index *historyIndex) smallSelection(
	ctx context.Context,
	table partTable,
	filter string,
	args []any,
) (bool, error) {
	var count int

	query := "SELECT count(*) FROM (SELECT p.id FROM conversations c JOIN " +
		"files f ON f.id=c.file_id CROSS JOIN " + table.name + " p ON " +
		"p.conversation_id=c.id WHERE " + filter + " LIMIT ?)"

	values := append(append([]any{}, args...), directoryScanThreshold+1)
	if err := index.conn.queryRow(query, values...).Scan(ctx, &count); err != nil {
		return false, index.failure(fmt.Errorf("select indexed parts: %w", err))
	}

	return count <= directoryScanThreshold, nil
}

func (index *historyIndex) preferLiteral(
	ctx context.Context,
	table partTable,
	filter string,
	args []any,
	phrase string,
	scoped bool,
) (bool, error) {
	if !scoped {
		return index.smallSelection(ctx, table, filter, args)
	}

	var pages int64

	query := "SELECT coalesce(sum(1+length(CAST(p.body AS BLOB))/(SELECT " +
		"page_size FROM pragma_page_size)),0) FROM conversations c " +
		"JOIN files f ON f.id=c.file_id CROSS JOIN " + table.name + " p INDEXED " +
		"BY " + table.conversation + " ON p.conversation_id=c.id WHERE " + filter
	if err := index.conn.queryRow(query, args...).Scan(ctx, &pages); err != nil {
		return false, index.failure(fmt.Errorf("measure selected parts: %w", err))
	}

	if pages <= directoryScanThreshold {
		return true, nil
	}

	var candidates int64
	if err := index.conn.queryRow("SELECT count(*) FROM (SELECT rowid FROM "+table.fullText+
		" WHERE "+table.fullText+" MATCH ? LIMIT ?)", phrase, pages+1).
		Scan(ctx, &candidates); err != nil {
		return false, index.failure(fmt.Errorf("measure trigram candidates: %w", err))
	}

	return candidates > pages, nil
}

// matches reads one history group. Child conversations with the parent's
// session identity fold their text matches into the parent conversation; any
// other child conversation is matched on its own.
func (index *historyIndex) matches(
	ctx context.Context,
	scan *indexScan,
	group []groupFile,
) error {
	s := scan.queryPlan
	if s.mode == scanModeRefresh {
		return nil
	}

	if s.mode == scanModeSearch {
		candidate, err := index.groupCandidate(ctx, s, group)
		if err != nil || !candidate {
			return err
		}
	}

	conversations, err := index.foldGroup(ctx, s, group)
	if err != nil {
		return err
	}

	return index.collectMatches(ctx, scan, conversations)
}

// groupCandidate replans a group with a changed file and reports whether any
// file of the group has a matching part or title. The whole group is replanned
// because the index-wide plan may skip a family whose stored files could not
// match every term together.
func (index *historyIndex) groupCandidate(
	ctx context.Context,
	s *queryPlan,
	group []groupFile,
) (bool, error) {
	if slices.ContainsFunc(group, func(member groupFile) bool { return member.changed }) {
		files := make([]int64, len(group))
		for i, member := range group {
			files[i] = member.file.id
		}

		if err := index.refreshPlans(ctx, s, files); err != nil {
			return false, err
		}
	}

	return slices.ContainsFunc(
		group,
		func(member groupFile) bool { return index.candidates[member.file.id] },
	), nil
}

// qualifies reports whether the planned conversation id satisfies the query.
func (index *historyIndex) qualifies(s *queryPlan, id int64) bool {
	if index.excluded[id] {
		return false
	}

	var parts conversationHits
	if plan := index.plans[id]; plan != nil {
		parts = plan.conversationHits
	}

	return s.qualifies(parts, index.titles[id])
}

// foldGroup returns the parent's conversations, with the plans of children
// that share their session identity folded in, followed by the remaining child
// conversations.
func (index *historyIndex) foldGroup(
	ctx context.Context,
	s *queryPlan,
	group []groupFile,
) ([]indexedConversation, error) {
	fresh := slices.ContainsFunc(group, func(member groupFile) bool { return member.changed })

	members := make([][]indexedConversation, len(group))

	var ids []int64

	for i, member := range group {
		read, err := index.readConversations(ctx, member.file.id, fresh)
		if err != nil {
			return nil, err
		}

		members[i] = read
		for _, c := range read {
			ids = append(ids, c.id)
		}
	}

	if fresh {
		if err := index.findToolHits(ctx, s, ids); err != nil {
			return nil, err
		}
	}

	conversations := slices.Clone(members[0])
	parents := len(conversations)

	for _, children := range members[1:] {
		for _, child := range children {
			owner := ownerConversation(conversations[:parents], child.conversation.SessionID)
			if owner == 0 {
				conversations = append(conversations, child)
				continue
			}

			index.plans[owner] = foldPlan(
				index.plans[owner],
				index.plans[child.id],
				s.query.Excerpts,
			)
			index.excluded[owner] = index.excluded[owner] || index.excluded[child.id]
			index.toolHits[owner] = index.toolHits[owner].or(index.toolHits[child.id])
		}
	}

	return conversations, nil
}

func ownerConversation(conversations []indexedConversation, sessionID string) int64 {
	for _, c := range conversations {
		if c.conversation.SessionID == sessionID {
			return c.id
		}
	}

	return 0
}

// foldPlan adds a child conversation's plan to its owner's. Excerpt parts keep
// the owner's first, then the child's, like a direct scan reading the files in
// that order.
func foldPlan(owner *indexedMatches, child *indexedMatches, excerpts int) *indexedMatches {
	if child == nil {
		return owner
	}

	if owner == nil {
		owner = &indexedMatches{
			count:    0,
			hits:     make([]bool, len(child.hits)),
			best:     0,
			excerpts: excerptPool[int64]{candidates: nil, kept: nil},
		}
	}

	owner.conversationHits.absorb(child.conversationHits)
	owner.excerpts.absorb(&child.excerpts, excerpts)

	return owner
}

func (index *historyIndex) readConversations(
	ctx context.Context,
	fileID int64,
	fresh bool,
) ([]indexedConversation, error) {
	if index.listed != nil && !fresh {
		return index.listed[fileID], nil
	}

	var conversations []indexedConversation

	err := index.eachConversation(
		ctx,
		fileID,
		func(c indexedConversation) { conversations = append(conversations, c) },
	)

	return conversations, err
}

func (index *historyIndex) eachConversation(
	ctx context.Context,
	fileID int64,
	visit func(indexedConversation),
) (err error) {
	rows, err := index.queries.conversations.QueryContext(ctx, fileID)
	if err != nil {
		return index.failure(fmt.Errorf("query indexed conversations: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var (
			c        indexedConversation
			metadata string
		)
		if err := rows.Scan(&c.id, &metadata); err != nil {
			return fmt.Errorf("read indexed conversation: %w", err)
		}

		if err := json.Unmarshal([]byte(metadata), &c.conversation); err != nil {
			return fmt.Errorf("decode indexed conversation: %w", err)
		}

		visit(c)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan indexed conversations: %w", err)
	}

	return nil
}

func (index *historyIndex) collectMatches(
	ctx context.Context,
	scan *indexScan,
	conversations []indexedConversation,
) error {
	for _, c := range conversations {
		if !scan.query.GroupSubagents {
			if err := index.collectMatch(ctx, scan, c); err != nil {
				return err
			}

			continue
		}

		held, err := index.heldState(ctx, scan.queryPlan, c)
		if err != nil {
			return err
		}

		scan.hold(held)
	}

	return nil
}

// collectMatch keeps the match of one conversation that qualifies, with its
// excerpts read now unless the scan keeps it for later.
func (index *historyIndex) collectMatch(
	ctx context.Context,
	scan *indexScan,
	c indexedConversation,
) error {
	s, keep := scan.queryPlan, scan.keep

	plan := index.plans[c.id]
	if (s.mode == scanModeSearch && !index.qualifies(s, c.id)) ||
		!s.query.acceptsToolHits(index.toolHits[c.id]) {
		return nil
	}

	match := Match{
		Conversation:   c.conversation,
		Excerpts:       nil,
		MatchingParts:  0,
		Score:          0,
		ResumeCommand:  nil,
		RegistryStates: nil,
	}

	if s.mode == scanModeSearch && s.query.Sort == SortRelevance {
		var parts conversationHits
		if plan != nil {
			parts = plan.conversationHits
		}

		match.Score = s.score(parts, index.titles[c.id], c.conversation.Messages)
	}

	if s.mode == scanModeList || s.query.Limit > 0 {
		if plan != nil {
			match.MatchingParts = plan.count
		}

		keep(ctx, match, c.id)

		return nil
	}

	if err := index.readExcerpts(ctx, s, c.id, &match); err != nil {
		return err
	}

	keep(ctx, match, 0)

	return nil
}

// readExcerpts reads the parts the plan selects, in plan order, which folded
// child conversations extend after the owner's own parts.
func (index *historyIndex) readExcerpts(
	ctx context.Context,
	s *queryPlan,
	id int64,
	match *Match,
) error {
	plan := index.plans[id]
	if plan == nil {
		match.Excerpts, match.MatchingParts = nil, 0
		return nil
	}

	ids := plan.excerpts.pick(s.query.Excerpts)

	parts, err := index.readParts(ctx, ids)
	if err != nil {
		return err
	}

	var excerpts []Excerpt

	for _, partID := range ids {
		if part, ok := parts[partID]; ok {
			excerpts = append(excerpts, s.partExcerpt(part))
		}
	}

	match.Excerpts = ownExcerptPaths(excerpts, match.Conversation.Path)
	match.MatchingParts = plan.count

	return nil
}

// partExcerpt builds the excerpt of a stored part around its first match.
func (s *queryPlan) partExcerpt(part Excerpt) Excerpt {
	normalized := part.Text
	if !s.query.CaseSensitive {
		normalized = fold(part.Text)
	}

	_, anchor, length, _ := s.partHits(part.Text, normalized)
	excerpt := s.excerpt(
		part.Role,
		part.Text,
		anchor,
		length,
		part.MessageID,
		part.Line,
		part.Timestamp,
	)
	excerpt.Path = part.Path

	return excerpt
}

func (index *historyIndex) readParts(ctx context.Context, ids []int64) (map[int64]Excerpt, error) {
	parts := make(map[int64]Excerpt, len(ids))
	err := index.eachPartText(ctx, ids, func(id int64, excerpt Excerpt) { parts[id] = excerpt })

	return parts, err
}

func (index *historyIndex) eachPartText(
	ctx context.Context,
	ids []int64,
	visit func(int64, Excerpt),
) (err error) {
	if len(ids) == 0 {
		return nil
	}

	arg, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("encode indexed text ids: %w", err)
	}

	rows, err := index.queries.parts.QueryContext(ctx, string(arg))
	if err != nil {
		return index.failure(fmt.Errorf("query indexed text: %w", err))
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var (
			part      int64
			excerpt   Excerpt
			timestamp string
		)
		if err := rows.Scan(
			&part,
			&excerpt.Role,
			&excerpt.Text,
			&excerpt.MessageID,
			&excerpt.Line,
			&timestamp,
			&excerpt.Path,
		); err != nil {
			return fmt.Errorf("read indexed text: %w", err)
		}

		excerpt.Timestamp = transcript.ParseNativeTime(timestamp)
		visit(part, excerpt)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan indexed text: %w", err)
	}

	return nil
}

// refreshPlans replans the conversations of rewritten or appended histories
// before they are read.
func (index *historyIndex) refreshPlans(
	ctx context.Context,
	s *queryPlan,
	files []int64,
) (err error) {
	scope, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("encode refreshed histories: %w", err)
	}

	rows, err := index.conn.QueryContext(
		ctx,
		"SELECT id FROM conversations WHERE file_id IN (SELECT value FROM json_each(?))",
		string(scope),
	)
	if err != nil {
		return index.failure(fmt.Errorf("refresh indexed candidates: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return fmt.Errorf("read refreshed candidate: %w", err)
		}

		delete(index.plans, id)
		delete(index.excluded, id)
		delete(index.titles, id)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("scan refreshed candidates: %w", err)
	}

	for _, file := range files {
		delete(index.candidates, file)
	}

	return index.findParts(ctx, s, files)
}

func (queries *indexQueries) close() error {
	var err error

	for _, stmt := range []*indexStatement{queries.conversations, queries.parts} {
		if stmt != nil {
			err = errors.Join(err, stmt.Close())
		}
	}

	if err != nil {
		return fmt.Errorf("close indexed queries: %w", err)
	}

	return nil
}
