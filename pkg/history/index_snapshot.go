package history

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

const (
	topFetchMinBatch = 16
	topFetchExtra    = 4
)

type snapshotTopTracker struct {
	plan      *queryPlan
	sort      Sort
	limit     int
	accepted  int
	validKeys int
	bound     int64
}

type scoredConversation struct {
	id     int64
	fileID int64
	key    int64
}

// loadScope loads only the histories a snapshot search or listing reads: the
// families of histories with candidate text or titles, or the histories of
// listed conversations, and histories with stored diagnostics. The plan is
// computed first, so unrelated histories are never read.
func (index *historyIndex) loadScope(ctx context.Context, s *queryPlan) error {
	if err := index.prepareQuery(ctx, s); err != nil {
		return err
	}

	files := index.scopeFiles(s)

	// The planner would otherwise walk every history of the source range.
	// Every ID in files already satisfied index.sourceFilter during planning.
	if len(files) > 0 {
		if err := index.loadFilesFiltered(ctx, historyScope{
			clause: "json_each(?) j CROSS JOIN files f ON f.id=j.value",
			args:   []any{idList(files)},
		}, "", false); err != nil {
			return err
		}
	}

	if err := index.loadFiles(
		ctx,
		historyScope{clause: "files f INDEXED BY files_diagnostics", args: nil},
		"f.issues<>'[]' OR f.omitted>0",
	); err != nil {
		return err
	}

	return index.prefetchScopeConversations(ctx, s)
}

func (index *historyIndex) scopeFiles(s *queryPlan) []int64 {
	var files []int64

	switch s.mode {
	case scanModeSearch:
		families := index.planFamilies()
		owners := map[int64]bool{}

		for file, candidate := range index.candidates {
			if candidate {
				owners[families.of(file)] = true
			}
		}

		files = families.files(owners)
	case scanModeList:
		for file := range index.listed {
			files = append(files, file)
		}

		slices.Sort(files)
	case scanModeRefresh:
	}

	return files
}

func (index *historyIndex) prefetchScopeConversations(ctx context.Context, s *queryPlan) error {
	switch s.mode {
	case scanModeSearch:
		return index.prefetchSearchConversations(ctx, s)
	case scanModeList:
		if index.listedPruned {
			return index.prefetchDiagnosticConversations(ctx)
		}
	case scanModeRefresh:
	}

	return nil
}

func newSnapshotTopTracker(s *queryPlan) *snapshotTopTracker {
	if s.query.Limit <= 0 || s.query.GroupSubagents || s.query.Presence != "" {
		return nil
	}

	switch s.query.Sort {
	case "", SortUpdated, SortCreated, SortMessages:
		return &snapshotTopTracker{
			plan:      s,
			sort:      s.query.Sort,
			limit:     s.query.Limit,
			accepted:  0,
			validKeys: 0,
			bound:     0,
		}
	case SortMatches, SortRelevance:
		return nil
	default:
		return nil
	}
}

func snapshotOrderExpr(sort Sort) string {
	switch sort {
	case SortCreated:
		return fmt.Sprintf(
			"CASE WHEN c.started=%d THEN %d ELSE c.started END",
			unknownStarted,
			int64(math.MinInt64),
		)
	case SortMessages:
		return "c.messages"
	case "", SortUpdated, SortMatches, SortRelevance:
		return "c.active"
	default:
		return "c.active"
	}
}

func (t *snapshotTopTracker) orderExpr() string {
	return snapshotOrderExpr(t.sort)
}

func (t *snapshotTopTracker) done(rowKey int64) bool {
	return t != nil && t.validKeys >= t.limit && t.accepted > t.limit && rowKey < t.bound
}

func (t *snapshotTopTracker) primaryKey(c Conversation) (int64, bool) {
	switch t.sort {
	case SortCreated:
		if !c.CreatedAt.IsZero() {
			return c.CreatedAt.Unix(), true
		}

		return 0, false
	case SortMessages:
		return int64(c.Messages), true
	case "", SortUpdated, SortMatches, SortRelevance:
		if !c.UpdatedAt.IsZero() {
			return c.UpdatedAt.Unix(), true
		}

		return 0, false
	default:
		return 0, false
	}
}

func (t *snapshotTopTracker) record(c Conversation, independent bool) {
	if t == nil || !independent || c.SessionID == "" {
		return
	}

	if !strings.HasPrefix(c.SessionID, t.plan.sessionPrefix) || !t.plan.query.Filter.accepts(c) {
		return
	}

	t.accepted++

	key, valid := t.primaryKey(c)
	if !valid {
		return
	}

	t.validKeys++
	if t.validKeys <= t.limit && (t.validKeys == 1 || key < t.bound) {
		t.bound = key
	}
}

func fileHasIssues(file indexedFile) bool {
	return (file.issues != "[]" && file.issues != "") || file.omitted > 0
}

func (index *historyIndex) sortListedFiles(fileIDs []int64) {
	for _, fileID := range fileIDs {
		conversations := index.listed[fileID]
		if len(conversations) <= 1 {
			continue
		}

		slices.SortFunc(
			conversations,
			func(a, b indexedConversation) int { return cmp.Compare(a.id, b.id) },
		)
		index.listed[fileID] = conversations
	}
}

func (index *historyIndex) prefetchSearchConversations(ctx context.Context, s *queryPlan) error {
	index.listed = make(map[int64][]indexedConversation, len(index.files))
	if len(index.files) == 0 {
		return nil
	}

	fullFiles, fullFileIDs := index.classifyFullFiles(s.query.GroupSubagents)
	if len(fullFileIDs) > 0 {
		if err := index.loadConversationsByFiles(ctx, fullFileIDs); err != nil {
			return err
		}
	}

	if !s.query.GroupSubagents {
		if err := index.loadQualifyingConversations(ctx, s, fullFiles); err != nil {
			return err
		}
	}

	for fileID, conversations := range index.listed {
		if len(conversations) > 1 {
			slices.SortFunc(
				conversations,
				func(a, b indexedConversation) int { return cmp.Compare(a.id, b.id) },
			)
			index.listed[fileID] = conversations
		}
	}

	return nil
}

func (index *historyIndex) classifyFullFiles(groupSubagents bool) (map[int64]bool, []int64) {
	families := index.families
	fullFiles := make(map[int64]bool)

	var fullFileIDs []int64

	for _, file := range index.files {
		inFamily := families != nil &&
			(families.of(file.id) != file.id || len(families.members[file.id]) > 1)
		if groupSubagents || fileHasIssues(file) || inFamily {
			fullFiles[file.id] = true
			fullFileIDs = append(fullFileIDs, file.id)
		}
	}

	return fullFiles, fullFileIDs
}

func (index *historyIndex) loadConversationsByFiles(ctx context.Context, fileIDs []int64) error {
	err := index.eachRow(
		ctx,
		"SELECT c.id,c.file_id,c.metadata FROM json_each(?) j CROSS JOIN conversations c ON c.file_id=j.value",
		[]any{idList(fileIDs)},
		func(scan func(...any) error) error {
			var (
				conversation indexedConversation
				fileID       int64
				metadata     string
			)
			if err := scan(&conversation.id, &fileID, &metadata); err != nil {
				return err
			}

			if err := json.Unmarshal([]byte(metadata), &conversation.conversation); err != nil {
				return fmt.Errorf("decode indexed conversation: %w", err)
			}

			index.listed[fileID] = append(index.listed[fileID], conversation)

			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("prefetch indexed conversations: %w", err)
	}

	return nil
}

func (index *historyIndex) qualifyingConversationIDs(s *queryPlan) []int64 {
	convIDs := make([]int64, 0, len(index.plans)+len(index.titles))
	seen := make(map[int64]struct{}, len(index.plans)+len(index.titles))
	addConv := func(id int64) {
		if _, ok := seen[id]; ok {
			return
		}

		if !index.qualifies(s, id) || !s.query.acceptsToolHits(index.toolHits[id]) {
			return
		}

		seen[id] = struct{}{}
		convIDs = append(convIDs, id)
	}

	for id := range index.plans {
		addConv(id)
	}

	for id := range index.titles {
		addConv(id)
	}

	return convIDs
}

func (index *historyIndex) loadQualifyingConversations(
	ctx context.Context,
	s *queryPlan,
	skipFiles map[int64]bool,
) error {
	convIDs := index.qualifyingConversationIDs(s)
	if len(convIDs) == 0 {
		return nil
	}

	tracker := newSnapshotTopTracker(s)
	if tracker == nil {
		return index.loadAllQualifyingConversations(ctx, convIDs, skipFiles)
	}

	return index.loadRankedConversations(ctx, tracker, convIDs, skipFiles)
}

func (index *historyIndex) loadAllQualifyingConversations(
	ctx context.Context,
	convIDs []int64,
	skipFiles map[int64]bool,
) error {
	return index.eachRow(
		ctx,
		"SELECT c.id,c.file_id,c.metadata FROM json_each(?) j CROSS JOIN conversations c ON c.id=j.value",
		[]any{idList(convIDs)},
		func(scan func(...any) error) error {
			var (
				conversation indexedConversation
				fileID       int64
				metadata     string
			)
			if err := scan(&conversation.id, &fileID, &metadata); err != nil {
				return err
			}

			if skipFiles[fileID] {
				return nil
			}

			if err := json.Unmarshal([]byte(metadata), &conversation.conversation); err != nil {
				return fmt.Errorf("decode indexed conversation: %w", err)
			}

			index.listed[fileID] = append(index.listed[fileID], conversation)

			return nil
		},
	)
}

func (index *historyIndex) loadRankedConversations(
	ctx context.Context,
	tracker *snapshotTopTracker,
	convIDs []int64,
	skipFiles map[int64]bool,
) error {
	scored := index.rankQualifyingConversations(convIDs, skipFiles)
	if len(scored) == 0 {
		return nil
	}

	batchSize := max(tracker.limit+topFetchExtra, topFetchMinBatch)
	for start := 0; start < len(scored); {
		if tracker.done(scored[start].key) {
			break
		}

		end := min(start+batchSize, len(scored))
		for end < len(scored) && scored[end].key == scored[end-1].key {
			end++
		}

		loaded, err := index.fetchConversationBatch(ctx, scored[start:end])
		if err != nil {
			return err
		}

		for _, item := range scored[start:end] {
			if tracker.done(item.key) {
				return nil
			}

			conversation, ok := loaded[item.id]
			if !ok {
				continue
			}

			index.listed[item.fileID] = append(
				index.listed[item.fileID],
				indexedConversation{id: item.id, conversation: conversation},
			)
			tracker.record(conversation, true)
		}

		start = end
		batchSize *= 2
	}

	return nil
}

func (index *historyIndex) rankQualifyingConversations(
	convIDs []int64,
	skipFiles map[int64]bool,
) []scoredConversation {
	scored := make([]scoredConversation, 0, len(convIDs))

	for _, id := range convIDs {
		fileID, hasFile := index.convFile[id]
		sortKey, hasKey := index.convSortKey[id]

		if !hasFile || !hasKey || skipFiles[fileID] {
			continue
		}

		scored = append(scored, scoredConversation{id: id, fileID: fileID, key: sortKey})
	}

	slices.SortFunc(scored, func(a, b scoredConversation) int {
		if byKey := cmp.Compare(b.key, a.key); byKey != 0 {
			return byKey
		}

		return cmp.Compare(a.id, b.id)
	})

	return scored
}

func (index *historyIndex) fetchConversationBatch(
	ctx context.Context,
	batch []scoredConversation,
) (map[int64]Conversation, error) {
	batchIDs := make([]int64, len(batch))
	for i, item := range batch {
		batchIDs[i] = item.id
	}

	loaded := make(map[int64]Conversation, len(batchIDs))
	if err := index.eachRow(
		ctx,
		"SELECT c.id,c.metadata FROM json_each(?) j CROSS JOIN conversations c ON c.id=j.value",
		[]any{idList(batchIDs)},
		func(scan func(...any) error) error {
			var (
				id       int64
				metadata string
			)
			if err := scan(&id, &metadata); err != nil {
				return err
			}

			var conversation Conversation
			if err := json.Unmarshal([]byte(metadata), &conversation); err != nil {
				return fmt.Errorf("decode indexed conversation: %w", err)
			}

			loaded[id] = conversation

			return nil
		},
	); err != nil {
		return nil, fmt.Errorf("load ranked conversations: %w", err)
	}

	return loaded, nil
}

func (index *historyIndex) prefetchDiagnosticConversations(ctx context.Context) error {
	var missing []int64

	for _, file := range index.files {
		if !fileHasIssues(file) {
			continue
		}

		if _, loaded := index.listed[file.id]; !loaded {
			missing = append(missing, file.id)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	parentIDs, err := index.diagnosticParentIDs(ctx, missing)
	if err != nil {
		return err
	}

	if len(parentIDs) > 0 {
		if err := index.loadFiles(ctx, historyScope{
			clause: "json_each(?) j CROSS JOIN files f ON f.id=j.value",
			args:   []any{idList(parentIDs)},
		}, ""); err != nil {
			return err
		}

		missing = append(missing, parentIDs...)
	}

	if err := index.loadConversationsByFiles(ctx, missing); err != nil {
		return err
	}

	index.sortListedFiles(missing)

	return nil
}

func (index *historyIndex) diagnosticParentIDs(
	ctx context.Context,
	missing []int64,
) ([]int64, error) {
	var parentIDs []int64

	if err := index.eachRow(
		ctx,
		"SELECT DISTINCT p.id FROM files ch JOIN files p ON p.harness=ch.harness AND p.path=ch.parent_path "+
			"WHERE ch.parent_path<>'' AND ch.id IN (SELECT value FROM json_each(?))",
		[]any{idList(missing)},
		func(scan func(...any) error) error {
			var id int64
			if err := scan(&id); err != nil {
				return err
			}

			if _, loaded := index.listed[id]; !loaded {
				parentIDs = append(parentIDs, id)
			}

			return nil
		},
	); err != nil {
		return nil, fmt.Errorf("find diagnostic parent histories: %w", err)
	}

	return parentIDs, nil
}

// countSnapshotFiles reports every indexed history of the source as inspected,
// including those the snapshot did not need to load.
func (s *search) countSnapshotFiles(
	ctx context.Context,
	source Source,
	directory bool,
	status *SourceStatus,
) {
	root := source.Path
	if !directory {
		if resolved, err := resolveSymlinkFile(root); err == nil {
			root = resolved
		}
	}

	query, args := "SELECT count(*) FROM files WHERE harness=? AND path=?", []any{
		source.Harness,
		root,
	}
	if directory {
		prefix, upper := subtreeBounds(root)
		query = "SELECT (SELECT count(*) FROM files WHERE harness=? AND path>=? AND path<?) + " +
			"EXISTS(SELECT 1 FROM files WHERE harness=? AND path=?)"
		args = []any{source.Harness, prefix, upper, source.Harness, root}
	}

	var count int
	if err := s.index.conn.queryRow(query, args...).Scan(ctx, &count); err != nil {
		s.reportIndexError(
			source,
			source.Path,
			s.index.failure(fmt.Errorf("count indexed histories: %w", err)),
		)

		return
	}

	status.Files = count
}
