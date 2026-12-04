package history

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"

	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	maxScanWorkers = 16
	minScanWorkers = 2
)

var errSymlinkCycle = errors.New("too many levels of symbolic links")

// historyFile is one native history inside a source. Directory walks open and
// stat through their root to keep its containment guarantees. children are
// histories that belong to this file's conversation, in walk order.
type historyFile struct {
	path       string
	database   bool
	compressed bool
	open       func() (*os.File, error)
	stat       func() (os.FileInfo, error)
	children   []historyFile
}

type fileIssueBuffer struct {
	issues   map[string][]Issue
	omitted  map[string]int
	selected map[string]bool
	parents  map[string]string
}

// DefaultSources resolves native environment overrides and standard history
// locations. Missing directories are normal and do not make search incomplete.
// Unsupported readers remain visible in Result.Sources instead of appearing empty.
func DefaultSources() ([]Source, error) {
	home := harness.HomeDir()
	if home == "" {
		return nil, fmt.Errorf("locate history home: %w", harness.ErrHomeUnknown)
	}

	var sources []Source

	for _, adapter := range adapters.All() {
		reader := adapters.TranscriptFor(adapter.Definition().ID)
		if reader.Sources != nil {
			paths, err := reader.Sources(home)
			if err != nil {
				return nil, fmt.Errorf(
					"discover %s history sources: %w",
					adapter.Definition().ID,
					err,
				)
			}

			for _, path := range paths {
				sources = append(sources, Source{Harness: adapter.Definition().ID, Path: path})
			}
		}
	}

	return sources, nil
}

func newFileIssueBuffer() *fileIssueBuffer {
	return &fileIssueBuffer{
		issues:   make(map[string][]Issue),
		omitted:  make(map[string]int),
		selected: make(map[string]bool),
		parents:  make(map[string]string),
	}
}

func (buffer *fileIssueBuffer) recordIssue(issue Issue) {
	var omitted int

	buffer.issues[issue.Path], omitted = retainIssue(buffer.issues[issue.Path], issue)
	buffer.omitted[issue.Path] += omitted
}

// absorb records the issues of other, which buffered a pass whose result was
// kept.
func (buffer *fileIssueBuffer) absorb(other *fileIssueBuffer) {
	for _, issues := range other.issues {
		for _, issue := range issues {
			buffer.recordIssue(issue)
		}
	}

	for path, omitted := range other.omitted {
		buffer.omitted[path] += omitted
	}
}

func (buffer *fileIssueBuffer) issue(source Source, path string, err error) {
	buffer.recordIssue(Issue{Source: source, Path: path, Message: err.Error(), IsRecord: false})
}

func (buffer *fileIssueBuffer) recordProblem(source Source, path string, err error) {
	buffer.recordIssue(Issue{Source: source, Path: path, Message: err.Error(), IsRecord: true})
}

func (buffer *fileIssueBuffer) selectConversation(conversation Conversation, selected bool) {
	buffer.selected[conversation.Path] = buffer.selected[conversation.Path] ||
		(conversation.SessionID != "" && selected)
}

func supported(h registry.Harness) bool { return len(adapters.TranscriptFor(h).Patterns) > 0 }

func (s *search) forgetMissingDirectories(source Source, status SourceStatus) {
	if s.index == nil || status.Status != StatusMissing {
		return
	}

	s.index.forgetDirectories(source)
}

func (s *search) scanSource(ctx context.Context, source Source) {
	status := SourceStatus{Source: source, Status: StatusSearched, Files: 0}
	defer func() { s.result.Sources = append(s.result.Sources, status) }()

	resolved, info, ok := s.inspectSource(source, &status)
	if !ok {
		s.forgetMissingDirectories(resolved, status)
		return
	}

	source = resolved
	path := source.Path
	before := s.failureCount()

	var files []historyFile

	switch {
	case s.index != nil && s.index.snapshot:
		files = groupChildren(source.Harness, s.index.snapshotFiles(source, info.IsDir()))
	case info.IsDir():
		root, err := os.OpenRoot(path)
		if err != nil {
			s.issue(source, path, err)

			status.Status = StatusFailed

			return
		}
		defer s.closeReader(source, path, root)

		files = s.discoverDirectory(ctx, source, root)
	default:
		if file, ok := s.singleFile(source, path); ok {
			s.loadSourceMetadata(source, file.path, false)
			files = []historyFile{file}
		}
	}

	s.scanDiscovered(ctx, source, files, &status)

	if s.index != nil && s.index.snapshot {
		s.countSnapshotFiles(ctx, source, info.IsDir(), &status)
	}

	if s.failureCount() > before {
		status.Status = StatusFailed
	}
}

func (s *search) scanDiscovered(
	ctx context.Context,
	source Source,
	files []historyFile,
	status *SourceStatus,
) {
	switch {
	case s.mode == scanModeSearch && s.query.scansToolOutput():
		scanToolsFiles(ctx, s, source, files, status)
	case s.index != nil:
		s.scanIndex(ctx, source, files, status)
	default:
		s.scanFilesParallel(ctx, source, files, status)
	}
}

func (s *search) discoverDirectory(
	ctx context.Context,
	source Source,
	root *os.Root,
) []historyFile {
	s.loadSourceMetadata(source, source.Path, true)

	var files []historyFile
	if s.index == nil {
		files = s.walkDirectory(ctx, source, root)
	} else {
		files = s.index.walkDirectory(ctx, s.directoryScan(), source, root)
	}

	return groupChildren(source.Harness, files)
}

func (s *search) failureCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.failures
}

func (s *search) walkDirectory(ctx context.Context, source Source, root *os.Root) []historyFile {
	var files []historyFile

	cache := &directoryCache{
		source:   source,
		previous: nil,
		current:  make(map[string]indexedDirectory),
		files:    nil,
	}
	cache.walk(ctx, s.directoryScan(), root, ".", &files)

	return files
}

func (s *search) directoryScan() directoryScan {
	return directoryScan{
		check: s.checkScan,
		issue: s.issue,
		visit: s.shouldVisitEntry,
		selectFiles: func(source Source, files []string) []string {
			if selectFiles := adapters.TranscriptFor(
				source.Harness,
			).SelectFiles; selectFiles != nil {
				return selectFiles(files)
			}

			return files
		},
	}
}

// groupChildren attaches each history whose native parent was also found to
// that parent. A child whose parent is missing stays a history of its own.
func groupChildren(h registry.Harness, files []historyFile) []historyFile {
	parent := adapters.TranscriptFor(h).Parent
	if parent == nil {
		return files
	}

	positions := make(map[string]int, len(files))
	for i, file := range files {
		positions[file.path] = i
	}

	owners := make([]int, len(files))
	for i, file := range files {
		owners[i] = -1
		if owner, ok := positions[parent(file.path)]; ok && owner != i && !file.database {
			owners[i] = owner
		}
	}

	for i, owner := range owners {
		if owner >= 0 {
			files[owner].children = append(files[owner].children, files[i])
		}
	}

	grouped := files[:0]
	for i, file := range files {
		if owners[i] < 0 {
			grouped = append(grouped, file)
		}
	}

	return grouped
}

func rootFileWithInfo(
	h registry.Harness,
	root *os.Root,
	base string,
	relative string,
	cached os.FileInfo,
) historyFile {
	absolute := filepath.Join(base, relative)

	format := adapters.TranscriptFor(h).Format(relative)
	if format == transcript.FormatDatabase {
		return historyFile{
			path:       absolute,
			database:   true,
			open:       nil,
			stat:       func() (os.FileInfo, error) { return os.Stat(absolute) },
			children:   nil,
			compressed: false,
		}
	}

	statFn := func() (os.FileInfo, error) { return root.Stat(relative) }
	if cached != nil {
		statFn = func() (os.FileInfo, error) { return cached, nil }
	}

	return historyFile{
		path:       absolute,
		database:   false,
		compressed: format == transcript.FormatCompressed,
		open:       func() (*os.File, error) { return root.Open(relative) },
		stat:       statFn,
		children:   nil,
	}
}

// singleFile resolves an explicit file source. Non-regular files are skipped.
func (s *search) singleFile(source Source, path string) (historyFile, bool) {
	resolved, err := resolveSymlinkFile(path)
	if err != nil {
		s.issue(source, path, err)
		return historyFile{}, false
	}

	info, err := os.Lstat(resolved)
	if err != nil {
		s.issue(source, resolved, err)
		return historyFile{}, false
	}

	if !info.Mode().IsRegular() {
		return historyFile{}, false
	}

	format := adapters.TranscriptFor(source.Harness).Format(resolved)

	file := historyFile{
		path:       resolved,
		database:   format == transcript.FormatDatabase,
		open:       func() (*os.File, error) { return os.Open(resolved) },
		stat:       func() (os.FileInfo, error) { return os.Stat(resolved) },
		children:   nil,
		compressed: format == transcript.FormatCompressed,
	}
	if file.database {
		file.open = nil
	}

	return file, true
}

// scanFilesParallel scans without the index. Matches are ranked afterwards, so
// workers may finish files in any order.
func (s *search) scanFilesParallel(
	ctx context.Context,
	source Source,
	files []historyFile,
	status *SourceStatus,
) {
	if len(files) == 0 {
		return
	}

	workers := min(maxScanWorkers, len(files), max(minScanWorkers, runtime.GOMAXPROCS(0)))

	var (
		next, done, inspected atomic.Int64
		wg                    sync.WaitGroup
	)
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				i := int(next.Add(1)) - 1
				if i >= len(files) || ctx.Err() != nil || s.halted() {
					return
				}

				inspected.Add(int64(s.scanFileDirect(ctx, source, files[i])))

				var stats RefreshStats
				s.report(
					Progress{
						Source:           source,
						Done:             int(done.Add(1)),
						Total:            len(files),
						Refreshed:        0,
						Refresh:          stats,
						IndexUnavailable: false,
						Waiting:          false,
					},
				)
			}
		}()
	}

	wg.Wait()

	status.Files += int(inspected.Load())
}

// scanFileDirect parses one history with its children and returns how many
// files it inspected.
func (s *search) scanFileDirect(ctx context.Context, source Source, file historyFile) int {
	if !file.mayMatchTime(s.query.Filter) {
		return 1 + len(file.children)
	}

	buffer := newFileIssueBuffer()
	inspected := s.scanFileGroup(ctx, source, file, buffer)
	s.reportScopedIssues(buffer)

	return inspected
}

func (s *search) scanFileGroup(
	ctx context.Context,
	source Source,
	file historyFile,
	buffer *fileIssueBuffer,
) int {
	if file.database {
		s.parser().scanDatabase(ctx, source, file.path, buffer)
		return 1
	}

	inspected := 0

	prefilter := s.prefilter
	if !s.prefilterMembers(ctx, file) {
		prefilter = nil
	}

	t, ok := s.readTranscriptFile(ctx, source, file, buffer, prefilter)
	if ok {
		inspected++
	}

	for _, child := range file.children {
		c, ok := s.readTranscriptFile(ctx, source, child, buffer, prefilter)
		if !ok {
			continue
		}

		inspected++

		switch {
		case c == nil:
		case t != nil && c.match.Conversation.SessionID == t.match.Conversation.SessionID:
			buffer.parents[child.path] = t.match.Conversation.Path
			t.absorb(c, s.query.Excerpts)
		default:
			buffer.selectConversation(
				c.match.Conversation,
				s.issueConversationSelected(c.match.Conversation, s.transcriptQualifies(c)),
			)
			s.add(ctx, c)
		}
	}

	if t != nil {
		buffer.selectConversation(
			t.match.Conversation,
			s.issueConversationSelected(t.match.Conversation, s.transcriptQualifies(t)),
		)
		s.add(ctx, t)
	}

	return inspected
}

func (s *search) readTranscriptFile(
	ctx context.Context,
	source Source,
	file historyFile,
	buffer *fileIssueBuffer,
	prefilter *bytePrefilter,
) (*transcriptState, bool) {
	opened, err := file.open()
	if err != nil {
		buffer.issue(source, file.path, err)
		return nil, false
	}

	var parsed *transcriptState

	candidate, err := prefilter.matchesFile(ctx, opened)
	switch {
	case err != nil:
		buffer.issue(source, file.path, err)
	case candidate || file.compressed:
		parsed = s.parser().scanTranscript(ctx, source, file.path, opened, buffer)
	default:
		parsed = s.scanTitled(ctx, source, file.path, opened, buffer)
	}

	if err := opened.Close(); err != nil {
		buffer.issue(source, file.path, err)
	}

	return parsed, true
}

// scanTitled checks a history the prefilter rejected. Titles can come from
// outside the history's text, so it is parsed when the titles its identity
// carries match a term; otherwise only format issues are recorded.
func (s *search) scanTitled(
	ctx context.Context,
	source Source,
	path string,
	file *os.File,
	buffer *fileIssueBuffer,
) *transcriptState {
	identify := s.parser()
	identify.sink = discardTranscript{}

	scratch := newFileIssueBuffer()

	identified := identify.checkTranscriptFormat(ctx, source, path, file, scratch)
	if identified == nil ||
		!s.matchTitle(conversationTitle(identified.match.Conversation)).any() {
		buffer.absorb(scratch)
		return nil
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		buffer.issue(source, path, fmt.Errorf("rewind titled history: %w", err))
		return nil
	}

	return s.parser().scanTranscript(ctx, source, path, file, buffer)
}

func (f Filter) acceptsModificationTime(modified time.Time) bool {
	return f.Since.IsZero() || modified.IsZero() || !modified.Before(f.Since)
}

func (file historyFile) mayMatchTime(filter Filter) bool {
	if filter.Since.IsZero() {
		return true
	}

	info, err := file.stat()
	if err != nil || filter.acceptsModificationTime(info.ModTime()) {
		return true
	}

	if file.database {
		for _, suffix := range []string{"-wal", "-journal"} {
			info, err := os.Stat(file.path + suffix)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return true
			}

			if err == nil && filter.acceptsModificationTime(info.ModTime()) {
				return true
			}
		}
	}

	for _, child := range file.children {
		if child.mayMatchTime(filter) {
			return true
		}
	}

	return false
}

func (s *search) report(progress Progress) {
	if s.progress == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	progress.Refresh = progress.Refresh.snapshot()
	progress.IndexUnavailable = s.result.IndexUnavailable
	s.progress(progress)
}

func (s *search) shouldVisitEntry(source Source, path string, entry fs.DirEntry) (bool, bool) {
	if entry.IsDir() {
		return skipHistoryDirectory(source.Harness, path), false
	}

	if skip := adapters.TranscriptFor(source.Harness).SkipFile; skip != nil && skip(path) {
		return false, false
	}

	return false, entry.Type().IsRegular() && historyName(source.Harness, entry.Name())
}

func historyName(h registry.Harness, name string) bool {
	for _, pattern := range adapters.TranscriptFor(h).Patterns {
		matched, err := filepath.Match(pattern, name)
		if err == nil && matched {
			return true
		}
	}

	return false
}

func isIgnoredDirName(name string) bool {
	// Harness config roots contain extension dependency trees, which never hold native transcripts.
	switch name {
	case ".git",
		"node_modules",
		".cache",
		".npm",
		".cargo",
		"vendor",
		"__pycache__",
		".venv",
		"venv":
		return true
	default:
		return false
	}
}

func skipHistoryDirectory(h registry.Harness, path string) bool {
	if path == "." {
		return false
	}

	if isIgnoredDirName(filepath.Base(path)) {
		return true
	}

	if skip := adapters.TranscriptFor(h).SkipDirectory; skip != nil {
		return skip(path)
	}

	return false
}

// inspectSource resolves and stats a source before checking reader support, so an
// absent path reports missing rather than unsupported. Only an existing path
// without a verified reader is unsupported, and only then does it become an issue
// when the caller selected it explicitly or filtered by harness.
func (s *search) inspectSource(source Source, status *SourceStatus) (Source, fs.FileInfo, bool) {
	if source.Path == "" {
		status.Status = StatusFailed

		s.issue(source, "", ErrInvalidSource)

		return source, nil, false
	}

	path, err := filepath.Abs(source.Path)
	if err != nil {
		s.issue(source, source.Path, err)

		status.Status = StatusFailed

		return source, nil, false
	}

	source.Path = path

	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		status.Status = StatusMissing

		if s.explicitSources {
			s.issue(source, path, err)
		}

		return source, nil, false
	}

	if err != nil {
		s.issue(source, path, err)

		status.Status = StatusFailed

		return source, nil, false
	}

	if !supported(source.Harness) {
		status.Status = StatusUnsupported

		if len(s.query.Harnesses) > 0 || s.explicitSources {
			s.issue(source, path, ErrUnsupportedHarness)
		}

		return source, nil, false
	}

	return source, info, true
}

func (s *search) closeReader(source Source, path string, reader io.Closer) {
	if err := reader.Close(); err != nil {
		s.issue(source, path, err)
	}
}

func (s *search) checkScan(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("walk history: %w", err)
	}

	return nil
}

// resolveSymlinkFile resolves symlinks for a single file source while preserving
// the lexical directory path of non-symlink parents.
func resolveSymlinkFile(path string) (string, error) {
	for range 64 {
		info, err := os.Lstat(path)
		if err != nil {
			return "", fmt.Errorf("resolve symlink source: %w", err)
		}

		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}

		target, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("read symlink target: %w", err)
		}

		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}

		path = filepath.Clean(target)
	}

	return "", errSymlinkCycle
}

func (s *search) loadSourceMetadata(source Source, path string, isDir bool) {
	s.sourceMetadata = nil
	if load := adapters.TranscriptFor(source.Harness).SourceMetadata; load != nil {
		s.sourceMetadata = load(
			path,
			isDir,
			func(path string, err error) { s.issue(source, path, err) },
		)
	}
}
