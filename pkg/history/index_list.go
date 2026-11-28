package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
	"github.com/zigai/aht/v2/pkg/registry"
)

func (index *historyIndex) prefetchConversations(ctx context.Context, filter Filter) (err error) {
	predicate, args := index.selectionSQL(filter)

	parents, err := json.Marshal(index.listParents())
	if err != nil {
		return fmt.Errorf("encode indexed parents: %w", err)
	}

	query := "SELECT c.id,c.file_id,c.metadata FROM conversations c JOIN " +
		"files f ON f.id=c.file_id WHERE (" +
		predicate +
		") OR c.file_id IN (SELECT value FROM json_each(?)) ORDER BY " +

		"c.id"

	args = append(args, string(parents))

	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return index.failure(fmt.Errorf("prefetch indexed conversations: %w", err))
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	index.listed = map[int64][]indexedConversation{}

	for rows.Next() {
		var (
			conversation indexedConversation
			fileID       int64
			metadata     string
		)
		if err := rows.Scan(&conversation.id, &fileID, &metadata); err != nil {
			return fmt.Errorf("read listed conversation: %w", err)
		}

		if err := json.Unmarshal([]byte(metadata), &conversation.conversation); err != nil {
			return fmt.Errorf("decode listed conversation: %w", err)
		}

		index.listed[fileID] = append(index.listed[fileID], conversation)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan listed conversations: %w", err)
	}

	return nil
}

func (index *historyIndex) listParents() []int64 {
	parents := map[int64]bool{}

	for _, file := range index.files {
		harnessID := registry.Harness(file.harness)

		parent := adapters.TranscriptFor(harnessID).Parent
		if parent == nil {
			continue
		}

		path := parent(file.path)
		if path == "" {
			continue
		}

		if owner, ok := index.files[fileKey(Source{Harness: harnessID, Path: ""}, path)]; ok {
			parents[owner.id] = true
		}
	}

	ids := make([]int64, 0, len(parents))
	for id := range parents {
		ids = append(ids, id)
	}

	return ids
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
