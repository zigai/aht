package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

// prefetchConversations reads the conversations a listing visits: those the
// metadata selects, every conversation of the parent histories of selected
// child histories, which judge the conversations folded into them, and, with
// tool filters, the conversations of the child histories of selected
// histories, whose tool calls count for the conversations they fold into.
func (index *historyIndex) prefetchConversations(ctx context.Context, s *queryPlan) error {
	index.listed = map[int64][]indexedConversation{}
	index.listedPruned = false
	seen := map[int64]bool{}
	predicate, args := index.listSelectionPredicate(s)

	from := historyScope{clause: "conversations c JOIN files f ON f.id=c.file_id", args: nil}
	// Selective conversation columns lead; otherwise the planner walks every
	// history of the selected sources.
	if len(s.query.Dirs) > 0 || !s.query.Since.IsZero() {
		from.clause = "conversations c CROSS JOIN files f ON f.id=c.file_id"
	}

	hasChild, err := index.prefetchListedPrimary(ctx, s, from, predicate, args, seen)
	if err != nil {
		return err
	}

	selected := idList(slices.Collect(maps.Keys(index.listed)))

	conversationsByFile := historyScope{
		clause: "conversations c JOIN files f ON f.id=c.file_id",
		args:   nil,
	}

	if hasChild && len(index.listed) > 0 {
		if err := index.listConversations(
			ctx,
			conversationsByFile,
			index.sourceFilter+" AND f.id IN (SELECT p.id FROM files ch JOIN files p ON "+
				"p.harness=ch.harness AND p.path=ch.parent_path WHERE ch.parent_path<>'' AND "+
				"ch.id IN (SELECT value FROM json_each(?)))",
			append(slices.Clone(index.sourceArgs), selected),
			seen,
		); err != nil {
			return err
		}
	}

	if s.query.filtersTools() {
		if err := index.listConversations(
			ctx,
			conversationsByFile,
			index.sourceFilter+" AND f.parent_path<>'' AND f.id IN (SELECT ch.id FROM files p "+
				"JOIN files ch ON ch.harness=p.harness AND ch.parent_path=p.path WHERE "+
				"p.id IN (SELECT value FROM json_each(?)))",
			append(slices.Clone(index.sourceArgs), selected),
			seen,
		); err != nil {
			return err
		}
	}

	for file, conversations := range index.listed {
		slices.SortFunc(
			conversations,
			func(a, b indexedConversation) int { return cmp.Compare(a.id, b.id) },
		)
		index.listed[file] = conversations
	}

	return nil
}

func (index *historyIndex) listSelectionPredicate(s *queryPlan) (string, []any) {
	predicate, args := index.listSelectionSQL(s.query.Filter)
	if s.query.filtersTools() {
		if len(index.toolHits) == 0 {
			predicate += " AND (f.issues<>'[]' AND f.issues<>'')"
		} else {
			predicate += " AND (c.id IN (SELECT value FROM json_each(?)) OR (f.issues<>'[]' AND f.issues<>''))"

			args = append(args, idList(slices.Collect(maps.Keys(index.toolHits))))
		}
	}

	if s.sessionPrefix != "" {
		session, values := sessionPrefixSQL(s.sessionPrefix)
		predicate += " AND " + session

		args = append(args, values...)
	}

	return predicate, args
}

func (index *historyIndex) prefetchListedPrimary(
	ctx context.Context,
	s *queryPlan,
	from historyScope,
	predicate string,
	args []any,
	seen map[int64]bool,
) (bool, error) {
	tracker := newSnapshotTopTracker(s)
	if !index.snapshot || s.query.filtersTools() || tracker == nil {
		return true, index.listConversations(ctx, from, predicate, args, seen)
	}

	pruned, hasChild, err := index.listTopConversations(
		ctx,
		s,
		tracker,
		from,
		predicate,
		args,
		seen,
	)
	if err != nil {
		return false, err
	}

	index.listedPruned = pruned

	return hasChild, nil
}

func topListFromClause(s *queryPlan, tracker *snapshotTopTracker, from historyScope) string {
	if (tracker.sort == "" || tracker.sort == SortUpdated) &&
		len(s.query.Dirs) == 0 && len(s.query.Harnesses) == 0 &&
		s.query.GitBranch == "" && s.sessionPrefix == "" {
		return "conversations c INDEXED BY conversations_active CROSS JOIN files f ON f.id=c.file_id"
	}

	return from.clause
}

func (index *historyIndex) listTopConversations(
	ctx context.Context,
	s *queryPlan,
	tracker *snapshotTopTracker,
	from historyScope,
	predicate string,
	args []any,
	seen map[int64]bool,
) (_ bool, _ bool, err error) {
	clause := topListFromClause(s, tracker, from)
	expr := tracker.orderExpr()
	query := "SELECT c.id,c.file_id," + expr + ",c.metadata,f.parent_path FROM " + clause +
		" WHERE " + predicate + " ORDER BY " + expr + " DESC"

	rows, err := index.conn.QueryContext(ctx, query, slices.Concat(from.args, args)...)
	if err != nil {
		return false, false, index.failure(fmt.Errorf("prefetch indexed conversations: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	var (
		pruned   bool
		hasChild bool
	)

	for rows.Next() {
		var (
			conversation indexedConversation
			fileID       int64
			sortKey      int64
			metadata     string
			parentPath   string
		)
		if err := rows.Scan(
			&conversation.id,
			&fileID,
			&sortKey,
			&metadata,
			&parentPath,
		); err != nil {
			return false, false, fmt.Errorf("read listed conversation: %w", err)
		}

		if seen[conversation.id] {
			continue
		}

		if tracker.done(sortKey) {
			pruned = true
			break
		}

		if err := json.Unmarshal([]byte(metadata), &conversation.conversation); err != nil {
			return false, false, fmt.Errorf("decode listed conversation: %w", err)
		}

		seen[conversation.id] = true
		index.listed[fileID] = append(index.listed[fileID], conversation)
		hasChild = hasChild || parentPath != ""

		tracker.record(conversation.conversation, parentPath == "")
	}

	if err := rows.Err(); err != nil {
		return false, false, fmt.Errorf("scan listed conversations: %w", err)
	}

	return pruned, hasChild, nil
}

func (index *historyIndex) listConversations(
	ctx context.Context,
	from historyScope,
	predicate string,
	args []any,
	seen map[int64]bool,
) error {
	err := index.eachRow(
		ctx,
		"SELECT c.id,c.file_id,c.metadata FROM "+from.clause+" WHERE "+predicate+" ORDER BY c.id",
		slices.Concat(from.args, args),
		func(scan func(...any) error) error {
			var (
				conversation indexedConversation
				fileID       int64
				metadata     string
			)
			if err := scan(&conversation.id, &fileID, &metadata); err != nil {
				return err
			}

			if seen[conversation.id] {
				return nil
			}

			if err := json.Unmarshal([]byte(metadata), &conversation.conversation); err != nil {
				return fmt.Errorf("decode listed conversation: %w", err)
			}

			seen[conversation.id] = true
			index.listed[fileID] = append(index.listed[fileID], conversation)

			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("prefetch indexed conversations: %w", err)
	}

	return nil
}

// snapshotFiles lists the indexed histories of source in path order, as a
// directory walk or an explicit file would find them.
func (index *historyIndex) snapshotFiles(source Source, directory bool) []historyFile {
	root := source.Path
	if !directory {
		if resolved, err := resolveSymlinkFile(root); err == nil {
			root = resolved
		}
	}

	var (
		files         []historyFile
		prefix, upper string
	)
	if directory {
		prefix, upper = subtreeBounds(root)
	}

	candidates := index.filesByHarness[string(source.Harness)]
	formatOf := adapters.TranscriptFor(source.Harness).Format

	for _, file := range candidates {
		if directory {
			if file.path != root && (file.path < prefix || file.path >= upper) {
				continue
			}
		} else if file.path != root {
			continue
		}

		path := file.path
		format := formatOf(path)
		files = append(files, historyFile{
			path:       path,
			database:   format == transcript.FormatDatabase,
			compressed: format == transcript.FormatCompressed,
			open:       func() (*os.File, error) { return os.Open(path) },
			stat:       func() (os.FileInfo, error) { return os.Stat(path) },
			children:   nil,
		})
	}

	slices.SortFunc(files, func(a, b historyFile) int { return cmp.Compare(a.path, b.path) })

	return files
}
