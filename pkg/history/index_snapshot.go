package history

import (
	"context"
	"fmt"
	"slices"
)

// loadScope loads only the histories a snapshot search or listing reads: the
// families of histories with candidate text or titles, or the histories of
// listed conversations, and histories with stored diagnostics. The plan is
// computed first, so unrelated histories are never read.
func (index *historyIndex) loadScope(ctx context.Context, s *queryPlan) error {
	if err := index.prepareQuery(ctx, s); err != nil {
		return err
	}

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

	// The planner would otherwise walk every history of the source range.
	if err := index.loadFiles(ctx, historyScope{
		clause: "json_each(?) j CROSS JOIN files f ON f.id=j.value",
		args:   []any{idList(files)},
	}, ""); err != nil {
		return err
	}

	return index.loadFiles(
		ctx,
		historyScope{clause: "files f INDEXED BY files_diagnostics", args: nil},
		"f.issues<>'[]' OR f.omitted>0",
	)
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
		query = "SELECT count(*) FROM files WHERE harness=? AND (path=? OR (path>=? AND path<?))"

		args = append(args, prefix, upper)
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
