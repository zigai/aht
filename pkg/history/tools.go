package history

import (
	"context"
	"errors"
	"fmt"
)

func scanToolsFiles(
	ctx context.Context,
	s *search,
	source Source,
	files []historyFile,
	status *SourceStatus,
) {
	// The metadata pass finds every history a selected conversation lives in;
	// grouping happens once the histories themselves are scanned.
	filter := s.query.Filter
	filter.GroupSubagents = false

	metadata := new(search)
	metadata.scanEnvironment = s.scanEnvironment
	metadata.queryPlan = queryPlan{
		mode:          scanModeList,
		query:         (ListQuery{Filter: filter, Sort: "", Limit: 0}).searchQuery(),
		terms:         nil,
		exclude:       nil,
		prefilter:     nil,
		sessionPrefix: s.sessionPrefix,
	}

	metadata.reset()

	if err := metadata.prepare(); err != nil {
		s.fileIssue(source, source.Path, err)
		return
	}

	metadata.prefilter = s.prefilter
	metadata.result.IndexUnavailable = s.result.IndexUnavailable

	metadata.metadataFailures = make(map[string]bool)
	if s.index != nil {
		metadata.index = s.index
		metadata.scanIndex(ctx, source, files, status)
	} else {
		metadata.scanFilesParallel(ctx, source, files, status)
	}

	failures := s.failureCount()
	for _, issue := range metadata.result.Issues {
		s.recordIssue(issue)
	}

	s.failures = failures + metadata.failures
	s.result.OmittedIssues += metadata.result.OmittedIssues
	s.result.Refresh = append(s.result.Refresh, metadata.result.Refresh...)
	s.result.Reparsed = append(s.result.Reparsed, metadata.result.Reparsed...)

	s.indexErr = errors.Join(s.indexErr, metadata.indexErr)
	if ctx.Err() != nil || s.indexErr != nil {
		return
	}

	selected := make(map[string]bool, len(metadata.result.Matches))
	for _, match := range metadata.result.Matches {
		selected[match.Conversation.Path] = true
	}

	var candidates []historyFile

	for _, file := range files {
		candidate := selected[file.path]
		for _, child := range file.children {
			candidate = candidate || selected[child.path]
		}

		if candidate {
			candidates = append(candidates, file)
		}
	}

	s.toolsFailures = metadata.metadataFailures
	defer func() { s.toolsFailures = nil }()

	var scanned SourceStatus
	s.scanFilesParallel(ctx, source, candidates, &scanned)
}

func (s *search) prefilterMembers(ctx context.Context, file historyFile) bool {
	if len(file.children) == 0 {
		return true
	}

	return (s.metadataFailures != nil || s.toolsFailures != nil) &&
		file.mayMatchTime(s.query.Filter) &&
		!s.matchesFamily(ctx, file)
}

func (s *search) matchesFamily(ctx context.Context, file historyFile) bool {
	if s.prefilter == nil {
		return true
	}

	if len(s.prefilter.patterns) == 0 {
		return true
	}

	filters := make([]*bytePrefilter, s.prefilter.groups)
	for group := range filters {
		filters[group] = s.prefilter.group(group)
	}

	remaining := len(filters)
	if s.prefilter.anyGroup {
		remaining = 1
	}

	for _, member := range append([]historyFile{file}, file.children...) {
		if remaining <= 0 || member.database || member.compressed {
			return true
		}

		matched, err := member.matchCandidateTerms(ctx, filters)
		if err != nil {
			return true
		}

		remaining -= matched
	}

	return remaining <= 0
}

func (file historyFile) matchCandidateTerms(
	ctx context.Context,
	filters []*bytePrefilter,
) (int, error) {
	opened, err := file.open()
	if err != nil {
		return 0, fmt.Errorf("open tools candidate: %w", err)
	}

	matched := 0

	for index, filter := range filters {
		if filter == nil {
			continue
		}

		var candidate bool

		candidate, err = filter.matchesFile(ctx, opened)
		if err != nil {
			break
		}

		if candidate {
			filters[index] = nil
			matched++
		}
	}

	if err = errors.Join(err, opened.Close()); err != nil {
		return matched, fmt.Errorf("read tools candidate: %w", err)
	}

	return matched, nil
}
