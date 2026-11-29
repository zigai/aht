package history

import (
	"cmp"
	"context"
	"encoding/json"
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
	seen := map[int64]bool{}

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

	from := historyScope{clause: "conversations c JOIN files f ON f.id=c.file_id", args: nil}
	// Selective conversation columns lead; otherwise the planner walks every
	// history of the selected sources.
	if len(s.query.Dirs) > 0 || !s.query.Since.IsZero() {
		from.clause = "conversations c CROSS JOIN files f ON f.id=c.file_id"
	}

	if err := index.listConversations(ctx, from, predicate, args, seen); err != nil {
		return err
	}

	selected := idList(slices.Collect(maps.Keys(index.listed)))

	conversationsByFile := historyScope{
		clause: "conversations c JOIN files f ON f.id=c.file_id",
		args:   nil,
	}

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

	var files []historyFile

	for _, file := range index.files {
		if file.harness != string(source.Harness) ||
			(directory && !within(file.path, root)) || (!directory && file.path != root) {
			continue
		}

		path := file.path
		format := adapters.TranscriptFor(source.Harness).Format(path)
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
