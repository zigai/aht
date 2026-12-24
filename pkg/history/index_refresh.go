package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	hashChunkBytes    = 64 << 10
	refreshBatchBytes = 2 << 20
)

// errStaleResume reports that another process rewrote a history's index entry
// after this search parsed an append against the older checkpoint.
var errStaleResume = errors.New("history index changed while refreshing")

type indexCheckpoint struct {
	Conversation     Conversation      `json:"conversation"`
	Identity         string            `json:"identity"`
	Extra            string            `json:"extra"`
	Projection       string            `json:"projection"`
	Digest           string            `json:"digest"`
	HeaderSizes      []int64           `json:"header_sizes,omitempty"`
	Size             int64             `json:"size"`
	Lines            int               `json:"lines"`
	Recognized       bool              `json:"recognized"`
	Complete         bool              `json:"complete"`
	DatabaseSessions map[string]string `json:"database_sessions,omitempty"`
	DatabaseDigests  map[string]string `json:"database_digests,omitempty"`
}

// bufferedConversation is one parsed conversation waiting to be written.
// resumed marks the conversation continued from an append checkpoint; dropped
// marks one that turned out to lack a native session identity. tools and
// files are the names and paths its tool calls name, in first-seen order.
type bufferedConversation struct {
	conversation Conversation
	parts        []Excerpt
	tools        []string
	files        []string
	resumed      bool
	dropped      bool
}

// partStatements inserts parsed parts and tool calls with their full-text
// rows and the tools and files a conversation's tool calls name.
type partStatements struct {
	insertConv     *indexStatement
	updateConv     *indexStatement
	insertTitle    *indexStatement
	deleteSession  *indexStatement
	parts          *indexStatement
	partsFTS       *indexStatement
	toolCalls      *indexStatement
	toolsFTS       *indexStatement
	tools          *indexStatement
	files          *indexStatement
	next           int64
	partsBytes     int
	toolCallsBytes int
	titlesBytes    int
	onFailure      func(error) error
}

// indexWriter collects one history's parsed content off the database
// connection, so parse workers run in parallel and the single writer only
// inserts finished files.
type indexWriter struct {
	conversations []bufferedConversation
	open          bool
	checkpoint    indexCheckpoint
	resume        *indexCheckpoint
	hash          hash.Hash
	reason        string
	headers       []transcriptHeader
}

// refreshJob parses one changed history. previous is the file's indexed state
// when the job was created, and resumeID its first conversation row, which an
// append resume extends. titles, when set, keeps a history the prefilter
// rejects if its titles, which may come from outside its text, match a term.
type refreshJob struct {
	source    Source
	file      historyFile
	previous  indexedFile
	exists    bool
	resumeID  int64
	prefilter *bytePrefilter
	titles    *queryPlan
	filter    Filter
	metadata  map[string]string
	done      chan refreshResult
	rebuilt   bool
}

// refreshResult is a parsed history. openErr means the file could not be opened
// and was not inspected; failure means it was inspected but not parsed.
type refreshResult struct {
	stamp     string
	unchanged bool
	skipped   bool
	writer    *indexWriter
	issues    []Issue
	omitted   int
	openErr   error
	failure   error
	err       error
	bytes     int64
	parseTime time.Duration
	reason    string
}

// pendingFile keeps walk order: matches and diagnostics are reported in the
// order files were discovered, whichever worker parsed them. children are the
// file's child histories, refreshed separately and matched with it.
type pendingFile struct {
	file     historyFile
	filter   Filter
	job      *refreshJob
	database bool
	err      error
	children []pendingFile
}

// settledFile is a history whose index entry is ready to read; changed means
// this search stored it.
type settledFile struct {
	path    string
	changed bool
}

type refreshEntry struct {
	job    *refreshJob
	result refreshResult
}

type refreshBatch struct {
	entries []refreshEntry
	bytes   int
}

func stampFile(info os.FileInfo) string {
	id, changed := fileIdentity(info)

	return fmt.Sprintf(
		"%s:%s:%d:%d:%d",
		id,
		changed,
		info.Size(),
		info.ModTime().UnixNano(),
		info.Mode(),
	)
}

func stampPath(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("%T:%v", err, err)
	}

	return stampFile(info)
}

// databaseStamp includes both journal forms: WAL writes need not change the
// main database, so any of them changing refreshes the database's projection.
func databaseStamp(path string) string {
	return stampPath(path) + "|" + stampPath(path+"-wal") + "|" + stampPath(path+"-journal")
}

func transcriptExtra(metadata map[string]string, source Source, path string) string {
	if extra := adapters.TranscriptFor(source.Harness).ExtraStamp; extra != nil {
		return extra(path, metadata, stampPath)
	}

	return ""
}

func fileKey(source Source, path string) string { return string(source.Harness) + "\x00" + path }

// scanFiles refreshes and searches one source's histories. Unchanged files are
// answered from the index; changed files are parsed by workers and written by
// this goroutine in discovery order. Refreshes batch writes; searches commit
// each file before reading its matches.
func (index *historyIndex) scanFiles(
	ctx context.Context,
	s *indexScan,
	source Source,
	files []historyFile,
	status *SourceStatus,
) {
	if index.unavailable != nil {
		s.failure(source, source.Path, index.unavailable)
		return
	}

	if s.mode != scanModeRefresh {
		if err := index.prepareQuery(ctx, s.queryPlan); err != nil {
			index.report(s, source, source.Path, err)
			return
		}
	}

	workers := min(maxScanWorkers, max(minScanWorkers, runtime.GOMAXPROCS(0)))
	jobs, wg := startRefreshWorkers(ctx, workers)

	var stats RefreshStats

	progress := Progress{
		Source:           source,
		Done:             0,
		Total:            len(files),
		Refreshed:        0,
		Refresh:          stats,
		IndexUnavailable: false,
		Waiting:          false,
	}
	defer func() {
		s.refresh = append(
			s.refresh,
			SourceRefresh{Source: source, RefreshStats: progress.Refresh.snapshot()},
		)
	}()

	var queue []pendingFile

	batch := new(refreshBatch)
	current := index.checkUnchanged(ctx, s, source, files, workers)

	for _, file := range files {
		if ctx.Err() != nil || index.unavailable != nil || s.halted() {
			break
		}

		pending := index.pendFamily(ctx, s, source, file, jobs, current)

		queue = append(queue, pending)
		if len(queue) > 2*workers {
			index.finish(ctx, s, source, queue[0], status, &progress, batch)
			queue = queue[1:]
		}
	}

	close(jobs)

	for _, pending := range queue {
		index.finish(ctx, s, source, pending, status, &progress, batch)
	}

	wg.Wait()
	index.flushRefresh(ctx, s, batch, &progress)
}

func (index *historyIndex) pendFamily(
	ctx context.Context,
	s *indexScan,
	source Source,
	file historyFile,
	jobs chan<- *refreshJob,
	current map[string]bool,
) pendingFile {
	filter := s.query.Filter
	if index.snapshot {
		pending := pendingFile{
			file:     file,
			filter:   filter,
			job:      nil,
			err:      nil,
			children: nil,
			database: false,
		}
		for _, child := range file.children {
			pending.children = append(
				pending.children,
				pendingFile{
					file:     child,
					filter:   filter,
					job:      nil,
					err:      nil,
					children: nil,
					database: false,
				},
			)
		}

		return pending
	}

	prefilter := s.prefilterMembers(ctx, file)
	if len(file.children) > 0 && file.mayMatchTime(filter) {
		filter.Since = time.Time{}
	}

	pending := index.pend(ctx, s, source, file, jobs, prefilter, filter, current[file.path])
	for _, child := range file.children {
		pending.children = append(
			pending.children,
			index.pend(ctx, s, source, child, jobs, prefilter, filter, current[child.path]),
		)
	}

	return pending
}

// checkUnchanged stats a source's histories in parallel before they are
// refreshed in discovery order. It only reads the loaded snapshot, so it never
// touches the index connection.
func (index *historyIndex) checkUnchanged(
	ctx context.Context,
	s *indexScan,
	source Source,
	files []historyFile,
	workers int,
) map[string]bool {
	if index.snapshot {
		return nil
	}

	var members []historyFile
	for _, file := range files {
		members = append(members, file)
		members = append(members, file.children...)
	}

	current := make([]bool, len(members))

	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)

	for range min(workers, len(members)) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(members) || ctx.Err() != nil {
					return
				}

				current[i] = index.unchanged(s, source, members[i])
			}
		})
	}

	wg.Wait()

	unchanged := make(map[string]bool, len(members))
	for i, member := range members {
		unchanged[member.path] = current[i]
	}

	return unchanged
}

func startRefreshWorkers(ctx context.Context, workers int) (chan *refreshJob, *sync.WaitGroup) {
	jobs := make(chan *refreshJob)

	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for job := range jobs {
				job.done <- parseRefresh(ctx, job)
			}
		}()
	}

	return jobs, &wg
}

// unchanged uses the same identity, ctime, size, mtime, mode and sidecar stamp as
// an opened transcript. Check effective read access as well: cached content must
// not hide permission failures, including ACLs or changed process credentials.
// A miss is parsed, which rechecks the opened file's identity.
func (index *historyIndex) unchanged(s *indexScan, source Source, file historyFile) bool {
	stored, exists := index.files[fileKey(source, file.path)]
	if !exists {
		return false
	}

	if file.database {
		return databaseStamp(file.path) == stored.stamp
	}

	info, err := file.stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}

	stamp := stampFile(info) + "|" + transcriptExtra(s.sourceMetadata, source, file.path)

	return stamp == stored.stamp &&
		readable(file.path)
}

// newJob prepares a reparse, reading the stored checkpoint the snapshot left
// out.
func (index *historyIndex) newJob(
	ctx context.Context,
	s *indexScan,
	source Source,
	file historyFile,
) (*refreshJob, error) {
	key := fileKey(source, file.path)

	previous, exists := index.files[key]
	if exists && previous.checkpoint == "" {
		if err := index.loadCheckpoint(ctx, &previous); err != nil {
			return nil, err
		}

		index.files[key] = previous
	}

	resumeID := previous.resumeID
	if file.database {
		resumeID = 0
	}

	return &refreshJob{
		source:    source,
		file:      file,
		previous:  previous,
		exists:    exists,
		resumeID:  resumeID,
		prefilter: nil,
		titles:    nil,
		filter:    s.query.Filter,
		metadata:  s.sourceMetadata,
		done:      make(chan refreshResult, 1),
		rebuilt:   index.rebuilt,
	}, nil
}

func (index *historyIndex) pend(
	ctx context.Context,
	s *indexScan,
	source Source,
	file historyFile,
	jobs chan<- *refreshJob,
	prefilter bool,
	filter Filter,
	unchanged bool,
) pendingFile {
	pending := pendingFile{
		file:     file,
		filter:   filter,
		job:      nil,
		database: false,
		err:      nil,
		children: nil,
	}
	if unchanged {
		return pending
	}

	if file.database {
		pending.database = true
		return pending
	}

	job, err := index.newJob(ctx, s, source, file)
	if err != nil {
		pending.err = err
		return pending
	}

	job.filter = filter
	if prefilter {
		job.prefilter = s.prefilter
		if s.searchesTitles() {
			job.titles = s.queryPlan
		}
	}

	pending.job = job
	jobs <- job

	return pending
}

// finish handles one history and its children in discovery order, settling
// each file before reading its committed matches.
func (index *historyIndex) finish(
	ctx context.Context,
	s *indexScan,
	source Source,
	pending pendingFile,
	status *SourceStatus,
	progress *Progress,
	batch *refreshBatch,
) {
	defer func() {
		progress.Done++
		s.report(*progress)
	}()

	parent, ok := index.settle(ctx, s, source, pending, status, progress, batch)

	var children []settledFile
	for _, child := range pending.children {
		if settled, ok := index.settle(ctx, s, source, child, status, progress, batch); ok {
			children = append(children, settled)
		}
	}

	if !ok {
		for _, child := range children {
			index.visit(ctx, s, source, child, nil)
		}

		return
	}

	index.visit(ctx, s, source, parent, children)
}

// settle refreshes or queues one history and reports whether its committed
// index entry can be read.
func (index *historyIndex) settle(
	ctx context.Context,
	s *indexScan,
	source Source,
	pending pendingFile,
	status *SourceStatus,
	progress *Progress,
	batch *refreshBatch,
) (settledFile, bool) {
	path := pending.file.path
	settled := settledFile{path: path, changed: false}

	if pending.database {
		index.flushRefresh(ctx, s, batch, progress)
		return index.settleDatabase(ctx, s, source, pending, status, progress)
	}

	if pending.job == nil {
		return settled, index.settleUnchanged(ctx, s, source, pending, status, progress)
	}

	result := <-pending.job.done

	if ctx.Err() != nil {
		return settled, false
	}

	progress.Refresh.Checked++

	if result.openErr != nil {
		s.fileIssue(source, path, result.openErr)
		return settled, false
	}

	status.Files++

	if result.skipped {
		progress.Refresh.Skipped++

		s.reportIssues(path, result.issues, result.omitted, nil)

		return settled, false
	}

	if err := errors.Join(result.failure, result.err); err != nil {
		index.report(s, source, path, err)
		return settled, false
	}

	if result.unchanged {
		progress.Refresh.Unchanged++
		return settled, true
	}

	if index.unavailable != nil {
		s.failure(source, source.Path, index.unavailable)
		return settled, false
	}

	if s.mode == scanModeRefresh {
		bytes := result.writer.textBytes()
		if batch.bytes+bytes > refreshBatchBytes {
			index.flushRefresh(ctx, s, batch, progress)
		}

		batch.entries = append(batch.entries, refreshEntry{job: pending.job, result: result})

		batch.bytes += bytes
		if batch.bytes >= refreshBatchBytes {
			index.flushRefresh(ctx, s, batch, progress)
		}

		return settled, false
	}

	return index.settleParsed(ctx, s, pending.job, result, progress)
}

// settleUnchanged reports whether a history that needs no parse can be read
// from the index: it was unchanged, or reading its stored state failed.
func (index *historyIndex) settleUnchanged(
	ctx context.Context,
	s *indexScan,
	source Source,
	pending pendingFile,
	status *SourceStatus,
	progress *Progress,
) bool {
	if pending.err != nil {
		index.report(s, source, pending.file.path, pending.err)
		return false
	}

	if ctx.Err() != nil {
		return false
	}

	status.Files++
	progress.Refresh.Checked++
	progress.Refresh.Unchanged++

	return index.snapshot || pending.file.mayMatchTime(pending.filter)
}

func (index *historyIndex) settleParsed(
	ctx context.Context,
	s *indexScan,
	job *refreshJob,
	result refreshResult,
	progress *Progress,
) (settledFile, bool) {
	source, path := job.source, job.file.path
	settled := settledFile{path: path, changed: false}

	file, storeTime, err := index.storeParsed(ctx, job, &result)
	if result.skipped {
		progress.Refresh.Skipped++

		s.reportIssues(path, result.issues, result.omitted, nil)

		return settled, false
	}

	if err != nil {
		index.report(s, source, path, err)
		return settled, false
	}

	index.files[fileKey(source, path)] = file

	if result.unchanged {
		progress.Refresh.Unchanged++
	} else {
		progress.Refreshed++
		s.refreshed(source, path, result, storeTime, &progress.Refresh)
	}

	settled.changed = true

	return settled, true
}

func (writer *indexWriter) textBytes() int {
	var bytes int

	for _, conversation := range writer.conversations {
		if conversation.dropped {
			continue
		}

		for _, part := range conversation.parts {
			bytes += len(part.Text)
		}
	}

	return bytes
}

func (index *historyIndex) storeBatch(
	ctx context.Context,
	entries []refreshEntry,
) ([]indexedFile, error) {
	if err := index.beginWrite(ctx); err != nil {
		return nil, err
	}

	statements, err := index.preparePartStatements(ctx)
	if err != nil {
		return nil, errors.Join(err, index.rollbackWrite(ctx))
	}

	files := make([]indexedFile, 0, len(entries))
	for _, entry := range entries {
		file, err := index.writeRefreshWithStatements(ctx, statements, entry.job, entry.result)
		if err != nil {
			return nil, errors.Join(err, statements.close(), index.rollbackWrite(ctx))
		}

		files = append(files, file)
	}

	if err := statements.close(); err != nil {
		return nil, errors.Join(err, index.rollbackWrite(ctx))
	}

	statements.flushBytes(index)

	if err := index.endWrite(ctx); err != nil {
		return nil, err
	}

	return files, nil
}

func (index *historyIndex) flushRefresh(
	ctx context.Context,
	s *indexScan,
	batch *refreshBatch,
	progress *Progress,
) {
	if len(batch.entries) == 0 {
		return
	}

	started := time.Now()

	files, err := index.storeBatch(ctx, batch.entries)
	if err == nil {
		progress.Refresh.StoreTime += time.Since(started)
	}

	for position, entry := range batch.entries {
		result := entry.result

		var (
			file      indexedFile
			storeTime time.Duration
		)

		if err == nil {
			file = files[position]
		} else {
			var retryErr error

			file, storeTime, retryErr = index.storeParsed(ctx, entry.job, &result)
			if retryErr != nil {
				index.report(s, entry.job.source, entry.job.file.path, retryErr)
				continue
			}
		}

		if result.skipped {
			progress.Refresh.Skipped++

			s.reportIssues(entry.job.file.path, result.issues, result.omitted, nil)

			continue
		}

		key := fileKey(entry.job.source, entry.job.file.path)
		index.files[key], index.seen[key] = file, true
		index.reportIssues(s, entry.job.source, file, nil)

		if result.unchanged {
			progress.Refresh.Unchanged++
		} else {
			progress.Refreshed++
			s.refreshed(entry.job.source, entry.job.file.path, result, storeTime, &progress.Refresh)
		}
	}

	batch.entries, batch.bytes = nil, 0

	s.report(*progress)
}

// visit reads a stored history and its children from the committed index.
func (index *historyIndex) visit(
	ctx context.Context,
	s *indexScan,
	source Source,
	parent settledFile,
	children []settledFile,
) {
	var group []groupFile

	for _, settled := range append([]settledFile{parent}, children...) {
		key := fileKey(source, settled.path)
		index.seen[key] = true

		file, ok := index.files[key]
		if !ok {
			continue
		}

		group = append(group, groupFile{file: file, changed: settled.changed})
	}

	if len(group) == 0 || group[0].file.path != parent.path {
		for _, member := range group {
			index.visitGroup(ctx, s, source, []groupFile{member})
		}

		return
	}

	index.visitGroup(ctx, s, source, group)
}

func (index *historyIndex) visitGroup(
	ctx context.Context,
	s *indexScan,
	source Source,
	group []groupFile,
) {
	if err := index.matches(ctx, s, group); err != nil {
		index.report(s, source, group[0].file.path, err)
		return
	}

	if err := index.reportGroupIssues(ctx, s, source, group); err != nil {
		index.report(s, source, group[0].file.path, err)
	}
}

func (index *historyIndex) reportGroupIssues(
	ctx context.Context,
	s *indexScan,
	source Source,
	group []groupFile,
) error {
	if s.mode == scanModeRefresh {
		for _, member := range group {
			index.reportIssues(s, source, member.file, nil)
		}

		return nil
	}

	pending := false
	for _, member := range group {
		pending = pending || (member.file.issues != "[]" && member.file.issues != "") ||
			member.file.omitted > 0
	}

	if !pending {
		return nil
	}

	selected, err := index.selectIssueMetadata(ctx, s, group)
	if err != nil {
		return err
	}

	for _, member := range group {
		index.reportIssues(s, source, member.file, selected)
	}

	return nil
}

func (index *historyIndex) selectIssueMetadata(
	ctx context.Context,
	s *indexScan,
	group []groupFile,
) (map[string]bool, error) {
	fresh := slices.ContainsFunc(group, func(member groupFile) bool { return member.changed })

	parents, err := index.readConversations(ctx, group[0].file.id, fresh)
	if err != nil {
		return nil, err
	}

	selected := make(map[string]bool)

	parentMetadata := make(map[string]indexedConversation, len(parents))
	for _, parent := range parents {
		c := parent.conversation

		selected[c.Path] = selected[c.Path] ||
			s.issueConversationSelected(c, index.qualifies(s.queryPlan, parent.id))
		if _, exists := parentMetadata[c.SessionID]; !exists {
			parentMetadata[c.SessionID] = parent
		}
	}

	for _, member := range group[1:] {
		children, err := index.readConversations(ctx, member.file.id, fresh)
		if err != nil {
			return nil, err
		}

		for _, child := range children {
			owner := child
			if parent, exists := parentMetadata[child.conversation.SessionID]; exists {
				owner = parent
			}

			selected[child.conversation.Path] = selected[child.conversation.Path] ||
				s.issueConversationSelected(
					owner.conversation,
					index.qualifies(s.queryPlan, owner.id),
				)
		}
	}

	return selected, nil
}

// report keeps failures that disable the index, so the search can restart
// against native history, and records every other failure as a diagnostic.
func (index *historyIndex) report(s *indexScan, source Source, path string, err error) {
	s.failure(source, path, err)
}

// parseRefresh reads one history into an indexWriter without touching the
// database, so it can run on any worker.
func parseRefresh(ctx context.Context, job *refreshJob) refreshResult {
	if !job.file.mayMatchTime(job.filter) {
		var result refreshResult

		result.skipped = true

		return result
	}

	started := time.Now()
	writer := newIndexWriter()
	reader := &parser{
		sourceMetadata:   job.metadata,
		writer:           writer,
		sink:             writer,
		selected:         func(*transcriptState) bool { return true },
		includeTools:     false,
		includeToolCalls: true,
	}

	buffer := newFileIssueBuffer()

	result, parsed := parseTranscriptRefresh(ctx, job, reader, writer, buffer)

	if !parsed && !result.skipped {
		return result
	}

	if err := ctx.Err(); err != nil {
		result.err = fmt.Errorf("refresh history: %w", err)
		return result
	}

	for _, issues := range buffer.issues {
		for _, issue := range issues {
			var omitted int

			result.issues, omitted = retainIssue(result.issues, issue)
			result.omitted += omitted
		}
	}

	for _, omitted := range buffer.omitted {
		result.omitted += omitted
	}

	if result.skipped {
		return result
	}

	result.writer = writer
	result.parseTime = time.Since(started)

	result.reason = writer.reason
	if result.reason == "" {
		result.reason = job.reparseReason()
	}

	return result
}

func (job *refreshJob) reparseReason() string {
	switch {
	case job.rebuilt:
		return "schema rebuild"
	case !job.exists:
		return "new file"
	default:
		return "changed file"
	}
}

func (job *refreshJob) isCurrent(stamp string) bool {
	return job.exists && stamp == job.previous.stamp
}

func parseTranscriptRefresh(
	ctx context.Context,
	job *refreshJob,
	reader *parser,
	writer *indexWriter,
	buffer *fileIssueBuffer,
) (refreshResult, bool) {
	var result refreshResult

	source, path := job.source, job.file.path

	file, err := job.file.open()
	if err != nil {
		result.openErr = err
		return result, false
	}

	result, ok := parseOpenTranscript(ctx, job, reader, writer, file, buffer)
	if ok && ctx.Err() == nil {
		dropPageCache(file)
	}

	if err := file.Close(); err != nil {
		result.issues = append(
			result.issues,
			Issue{Source: source, Path: path, Message: err.Error(), IsRecord: false},
		)
	}

	return result, ok
}

func (job *refreshJob) lacksTerms(ctx context.Context, file *os.File) (bool, error) {
	if adapters.TranscriptFor(job.source.Harness).
		Format(job.file.path) ==
		transcript.FormatCompressed {
		return false, nil
	}

	candidate, err := job.prefilter.matchesFile(ctx, file)

	return err == nil && !candidate, err
}

// skipsTitles checks a history the prefilter rejected: it reads the history's
// identity, recording format issues, and keeps the history only when its
// titles match a term. The file is rewound for a full parse.
func (job *refreshJob) skipsTitles(
	ctx context.Context,
	reader *parser,
	file *os.File,
	buffer *fileIssueBuffer,
) (bool, error) {
	identify := &parser{
		sourceMetadata:   reader.sourceMetadata,
		includeTools:     false,
		includeToolCalls: false,
		writer:           nil,
		sink:             discardTranscript{},
		selected:         reader.selected,
	}

	scratch := newFileIssueBuffer()

	identified := identify.forFile(job.source, job.file.path, scratch).
		checkTranscriptFormat(ctx, file)
	if job.titles == nil || identified == nil ||
		!job.titles.matchTitle(conversationTitle(identified.match.Conversation)).any() {
		buffer.absorb(scratch)
		return true, nil
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return false, fmt.Errorf("rewind titled history: %w", err)
	}

	return false, nil
}

func parseOpenTranscript(
	ctx context.Context,
	job *refreshJob,
	reader *parser,
	writer *indexWriter,
	file *os.File,
	buffer *fileIssueBuffer,
) (refreshResult, bool) {
	var result refreshResult

	source, path := job.source, job.file.path

	info, err := file.Stat()
	if err != nil {
		result.failure = err
		return result, false
	}

	extra := transcriptExtra(job.metadata, source, path)

	result.stamp = stampFile(info) + "|" + extra
	if result.skipped, result.err = job.lacksTerms(ctx, file); result.err != nil {
		return result, false
	}

	if result.skipped {
		if result.skipped, result.err = job.skipsTitles(
			ctx,
			reader,
			file,
			buffer,
		); result.skipped ||
			result.err != nil {
			return result, false
		}
	}

	if job.isCurrent(result.stamp) {
		result.unchanged = true
		return result, false
	}

	if err := writer.prepareTranscript(ctx, job, file, info, extra); err != nil {
		result.err = err
		return result, false
	}

	result.bytes = info.Size()
	if writer.resume != nil {
		result.bytes -= writer.resume.Size
	}

	if t := reader.forFile(source, path, buffer).scanTranscript(ctx, file); t != nil {
		reader.sink.conversation(ctx, t)
	}

	if err := writer.checkSnapshot(file, info); err != nil {
		result.err = err
		return result, false
	}

	return result, true
}

func (writer *indexWriter) prepareTranscript(
	ctx context.Context,
	job *refreshJob,
	file *os.File,
	info os.FileInfo,
	extra string,
) error {
	writer.checkpoint.Identity, _ = fileIdentity(info)
	writer.checkpoint.Extra = extra
	writer.checkpoint.Size = info.Size()

	if adapters.TranscriptFor(job.source.Harness).Format(job.file.path) != transcript.FormatJSONL {
		return nil
	}

	return writer.prepareAppendResume(ctx, file, job, info)
}

// store replaces one changed history inside its own transaction, so concurrent
// readers keep the last committed snapshot instead of waiting for a whole search.
// When another process stored the same stamp first, its entry is reused.
func (index *historyIndex) store(
	ctx context.Context,
	job *refreshJob,
	result refreshResult,
) (indexedFile, error) {
	if err := index.beginWrite(ctx); err != nil {
		return indexedFile{}, err
	}

	file, err := index.writeRefresh(ctx, job, result)
	if err != nil {
		return file, errors.Join(err, index.rollbackWrite(ctx))
	}

	if err := index.endWrite(ctx); err != nil {
		return indexedFile{}, err
	}

	return file, nil
}

func (index *historyIndex) storeParsed(
	ctx context.Context,
	job *refreshJob,
	result *refreshResult,
) (indexedFile, time.Duration, error) {
	started := time.Now()
	file, err := index.store(ctx, job, *result)

	elapsed := time.Since(started)
	retry := *job

	for attempt := 0; errors.Is(err, errStaleResume); attempt++ {
		retry.previous, retry.resumeID = file, file.resumeID
		if attempt > 0 {
			// Only a resume can go stale, so a whole reparse ends the retries.
			retry.resumeID = 0
		}

		*result = parseRefresh(ctx, &retry)
		if err := errors.Join(result.err, result.failure, result.openErr); err != nil {
			return file, elapsed, err
		}

		if result.skipped || result.unchanged {
			return file, elapsed, nil
		}

		started = time.Now()
		file, err = index.store(ctx, &retry, *result)
		elapsed += time.Since(started)
	}

	return file, elapsed, err
}

func (index *historyIndex) writeRefresh(
	ctx context.Context,
	job *refreshJob,
	result refreshResult,
) (indexedFile, error) {
	return index.writeRefreshWithStatements(ctx, nil, job, result)
}

func (index *historyIndex) writeRefreshWithStatements(
	ctx context.Context,
	statements *partStatements,
	job *refreshJob,
	result refreshResult,
) (indexedFile, error) {
	source, path, writer := job.source, job.file.path, result.writer

	current, exists, err := index.storedFile(ctx, source, path)
	if err != nil {
		return indexedFile{}, err
	}

	if exists && current.stamp == result.stamp {
		return current, nil
	}

	if writer.staleResume(job, current, exists) {
		return current, errStaleResume
	}

	if !exists {
		if current, err = index.addFile(ctx, source, path); err != nil {
			return indexedFile{}, err
		}
	}

	if writer.resume == nil {
		if _, err := index.tx.ExecContext(
			ctx,
			"DELETE FROM conversations WHERE file_id=?",
			current.id,
		); err != nil {
			return indexedFile{}, fmt.Errorf("replace indexed conversation: %w", err)
		}
	}

	first, err := index.writeConversations(ctx, statements, current.id, job.resumeID, writer)
	if err != nil {
		return indexedFile{}, err
	}

	current.resumeID = first

	return index.saveRefresh(ctx, source, path, result, current)
}

func (writer *indexWriter) staleResume(job *refreshJob, current indexedFile, exists bool) bool {
	return writer.resume != nil &&
		(!exists || current.checkpoint != job.previous.checkpoint || current.resumeID != job.resumeID)
}

func (index *historyIndex) addFile(
	ctx context.Context,
	source Source,
	path string,
) (indexedFile, error) {
	parent := adapters.TranscriptFor(source.Harness).Parent

	parentPath := ""
	if parent != nil {
		parentPath = parent(path)
	}

	if _, err := index.tx.ExecContext(
		ctx,
		"INSERT INTO files(harness,path,parent_path,stamp,checkpoint,issues,omitted) "+
			"VALUES(?,?,?,'','','[]',0)",
		source.Harness,
		path,
		parentPath,
	); err != nil {
		return indexedFile{}, index.failure(fmt.Errorf("add indexed history: %w", err))
	}

	current, _, err := index.storedFile(ctx, source, path)
	if err != nil {
		return indexedFile{}, err
	}

	return current, nil
}

// storedFile reads a history's committed entry inside the open transaction.
func (index *historyIndex) storedFile(
	ctx context.Context,
	source Source,
	path string,
) (indexedFile, bool, error) {
	var file indexedFile

	err := index.tx.queryRow("SELECT id,"+firstConversationSQL+",stamp,checkpoint,issues,omitted FROM files f WHERE "+
		"harness=? AND path=?", source.Harness, path).
		Scan(ctx,
			&file.id, &file.resumeID, &file.stamp, &file.checkpoint, &file.issues, &file.omitted,
		)
	file.harness, file.path = string(source.Harness), path

	switch {
	case err == nil:
		return file, true, nil
	case errors.Is(err, sql.ErrNoRows):
		return file, false, nil
	default:
		return file, false, index.failure(fmt.Errorf("identify indexed history: %w", err))
	}
}

func (index *historyIndex) finishLocalStatements(
	statements *partStatements,
	err error,
) error {
	err = errors.Join(err, statements.close())
	if err == nil {
		statements.flushBytes(index)
	}

	return err
}

// writeConversations stores the buffered conversations and returns the first
// conversation row of the history afterwards, or zero.
func (index *historyIndex) writeConversations(
	ctx context.Context,
	statements *partStatements,
	fileID int64, resumeID int64,
	writer *indexWriter,
) (_ int64, err error) {
	if statements == nil {
		statements, err = index.preparePartStatements(ctx)
		if err != nil {
			return 0, err
		}
		defer func() { err = index.finishLocalStatements(statements, err) }()
	}

	var first int64
	if writer.resume != nil {
		first = resumeID
	}

	for _, buffered := range writer.conversations {
		if buffered.dropped {
			if buffered.resumed {
				if _, err := index.tx.ExecContext(
					ctx,
					"DELETE FROM conversations WHERE id=?",
					resumeID,
				); err != nil {
					return 0, fmt.Errorf("remove indexed conversation: %w", err)
				}

				first = 0
			}

			continue
		}

		id, err := statements.upsertConversation(ctx, fileID, resumeID, buffered)
		if err != nil {
			return 0, err
		}

		if first == 0 {
			first = id
		}

		if err := statements.insertParts(ctx, id, buffered); err != nil {
			return 0, err
		}
	}

	return first, nil
}

func (statements *partStatements) flushBytes(index *historyIndex) {
	index.pendingPartsBytes += statements.partsBytes
	index.pendingToolCallsBytes += statements.toolCallsBytes
	index.pendingTitlesBytes += statements.titlesBytes
	statements.partsBytes = 0
	statements.toolCallsBytes = 0
	statements.titlesBytes = 0
}

func (statements *partStatements) upsertConversation(
	ctx context.Context,
	fileID int64,
	resumeID int64,
	buffered bufferedConversation,
) (int64, error) {
	c := buffered.conversation

	metadata, err := json.Marshal(c)
	if err != nil {
		return 0, fmt.Errorf("encode indexed conversation: %w", err)
	}

	columns := []any{
		string(metadata),
		c.SessionID,
		cleanIndexDir(c.CWD),
		cleanIndexDir(c.ProjectRoot),
		startedColumn(c),
		activeColumn(c),
		c.Messages,
		c.GitBranch,
		conversationTitle(c),
		c.ParentSessionID,
	}

	id := resumeID
	if buffered.resumed {
		_, err = statements.updateConv.ExecContext(ctx, append(columns, id)...)
	} else {
		var inserted sql.Result

		inserted, err = statements.insertConv.ExecContext(ctx, append([]any{fileID}, columns...)...)
		if err == nil {
			id, err = inserted.LastInsertId()
		}
	}

	if err != nil {
		return 0, statements.onFailure(fmt.Errorf("index conversation: %w", err))
	}

	if title := conversationTitle(c); title != "" {
		if _, err := statements.insertTitle.ExecContext(ctx, id, fold(title)); err != nil {
			return 0, statements.onFailure(fmt.Errorf("index conversation title: %w", err))
		}

		statements.titlesBytes += len(title)
	}

	return id, nil
}

// preparePartStatements prepares the part inserts of one write. Parts and
// tool calls draw their ids from one sequence above every stored id.
func (index *historyIndex) preparePartStatements(
	ctx context.Context,
) (_ *partStatements, err error) {
	statements := &partStatements{
		insertConv:     nil,
		updateConv:     nil,
		insertTitle:    nil,
		deleteSession:  nil,
		parts:          nil,
		partsFTS:       nil,
		toolCalls:      nil,
		toolsFTS:       nil,
		tools:          nil,
		files:          nil,
		next:           0,
		partsBytes:     0,
		toolCallsBytes: 0,
		titlesBytes:    0,
		onFailure:      index.failure,
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, statements.close())
		}
	}()

	for _, prepared := range []struct {
		target **indexStatement
		query  string
	}{
		{
			&statements.insertConv,
			"INSERT INTO conversations(file_id,metadata,session,cwd,root,started," +
				"active,messages,branch,title,parent_session) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		},
		{
			&statements.updateConv,
			"UPDATE conversations SET metadata=?,session=?,cwd=?,root=?,started=?,active=?," +
				"messages=?,branch=?,title=?,parent_session=? WHERE id=?",
		},
		{&statements.insertTitle, "INSERT INTO titles_fts(rowid,folded) VALUES(?,?)"},
		{&statements.deleteSession, "DELETE FROM conversations WHERE file_id=? AND session=?"},
		{
			&statements.parts,
			"INSERT INTO parts(id,conversation_id,role,body,message_id,line,timestamp) VALUES(?,?,?,?,?,?,?)",
		},
		{&statements.partsFTS, "INSERT INTO parts_fts(rowid,folded) VALUES(?,?)"},
		{
			&statements.toolCalls,
			"INSERT INTO tool_calls(id,conversation_id,body,message_id,line,timestamp) VALUES(?,?,?,?,?,?)",
		},
		{&statements.toolsFTS, "INSERT INTO tool_calls_fts(rowid,folded) VALUES(?,?)"},
		{&statements.tools, "INSERT OR IGNORE INTO conversation_tools(conversation_id,name) VALUES(?,?)"},
		{&statements.files, "INSERT OR IGNORE INTO conversation_files(conversation_id,path) VALUES(?,?)"},
	} {
		if *prepared.target, err = index.tx.PrepareContext(ctx, prepared.query); err != nil {
			return nil, fmt.Errorf("prepare history indexing: %w", err)
		}
	}

	if err := index.tx.queryRow(
		"SELECT max(coalesce((SELECT max(id) FROM parts),0),coalesce((SELECT max(id) FROM tool_calls),0))",
	).Scan(ctx, &statements.next); err != nil {
		return nil, index.failure(fmt.Errorf("read indexed part ids: %w", err))
	}

	return statements, nil
}

func (statements *partStatements) close() error {
	var err error

	for _, stmt := range []*indexStatement{
		statements.insertConv,
		statements.updateConv,
		statements.insertTitle,
		statements.deleteSession,
		statements.parts,
		statements.partsFTS,
		statements.toolCalls,
		statements.toolsFTS,
		statements.tools,
		statements.files,
	} {
		if stmt != nil {
			err = errors.Join(err, stmt.Close())
		}
	}

	return err
}

func (statements *partStatements) insertParts(
	ctx context.Context,
	conversationID int64,
	buffered bufferedConversation,
) error {
	for _, part := range buffered.parts {
		statements.next++
		id := statements.next
		timestamp := part.Timestamp.Format(time.RFC3339Nano)

		insert, fullText := statements.parts, statements.partsFTS
		args := []any{
			id,
			conversationID,
			string(part.Role),
			part.Text,
			part.MessageID,
			part.Line,
			timestamp,
		}

		if part.Role == RoleToolCall {
			insert, fullText = statements.toolCalls, statements.toolsFTS
			args = []any{id, conversationID, part.Text, part.MessageID, part.Line, timestamp}
		}

		if _, err := insert.ExecContext(ctx, args...); err != nil {
			return statements.onFailure(fmt.Errorf("index message text: %w", err))
		}

		// Context parts stay out of the full-text index: default searches never
		// read them, and role queries that do scan the parts table instead.
		if part.Role == RoleContext {
			continue
		}

		if _, err := fullText.ExecContext(ctx, id, fold(part.Text)); err != nil {
			return statements.onFailure(fmt.Errorf("index full-text message: %w", err))
		}

		if part.Role == RoleToolCall {
			statements.toolCallsBytes += len(part.Text)
		} else {
			statements.partsBytes += len(part.Text)
		}
	}

	for _, use := range []struct {
		insert *indexStatement
		values []string
	}{{statements.tools, buffered.tools}, {statements.files, buffered.files}} {
		for _, value := range use.values {
			if _, err := use.insert.ExecContext(ctx, conversationID, value); err != nil {
				return statements.onFailure(fmt.Errorf("index tool use: %w", err))
			}
		}
	}

	return nil
}

func startedColumn(c Conversation) int64 {
	if started := activeSince(c); !started.IsZero() {
		return started.Unix()
	}

	return unknownStarted
}

func activeColumn(c Conversation) int64 {
	if active := activeUntil(c); !active.IsZero() {
		return active.Unix()
	}

	return unknownActive
}

func (index *historyIndex) saveRefresh(
	ctx context.Context,
	source Source,
	path string,
	result refreshResult,
	previous indexedFile,
) (indexedFile, error) {
	writer := result.writer
	issues, omitted := result.issues, result.omitted

	if writer.resume != nil {
		var oldIssues []Issue
		if err := json.Unmarshal([]byte(previous.issues), &oldIssues); err != nil {
			return indexedFile{}, fmt.Errorf("decode previous index issues: %w", err)
		}
		// Existing diagnostics precede newly appended lines, preserving the cap.
		merged := oldIssues
		omitted += previous.omitted

		for _, issue := range issues {
			var dropped int

			merged, dropped = retainIssue(merged, issue)
			omitted += dropped
		}

		issues = merged
	}

	checkpoint, err := json.Marshal(writer.checkpoint)
	if err != nil {
		return indexedFile{}, fmt.Errorf("encode index checkpoint: %w", err)
	}

	if issues == nil {
		issues = []Issue{}
	}

	encoded, err := json.Marshal(issues)
	if err != nil {
		return indexedFile{}, fmt.Errorf("encode index issues: %w", err)
	}

	file := indexedFile{
		id:         previous.id,
		resumeID:   previous.resumeID,
		harness:    string(source.Harness),
		path:       path,
		stamp:      result.stamp,
		checkpoint: string(checkpoint),
		issues:     string(encoded),
		omitted:    omitted,
	}
	if _, err = index.tx.ExecContext(
		ctx,
		"UPDATE files SET stamp=?,checkpoint=?,issues=?,omitted=? WHERE id=?",
		file.stamp,
		file.checkpoint,
		file.issues,
		file.omitted,
		file.id,
	); err != nil {
		return file, index.failure(fmt.Errorf("save history checkpoint: %w", err))
	}

	return file, nil
}

func newIndexWriter() *indexWriter {
	var conversation Conversation

	checkpoint := indexCheckpoint{
		Conversation:     conversation,
		Identity:         "",
		Extra:            "",
		Projection:       "",
		Digest:           "",
		HeaderSizes:      nil,
		Size:             0,
		Lines:            0,
		Recognized:       false,
		Complete:         false,
		DatabaseSessions: nil,
		DatabaseDigests:  nil,
	}

	return &indexWriter{
		conversations: nil,
		open:          false,
		checkpoint:    checkpoint,
		resume:        nil,
		hash:          nil,
		headers:       nil,
		reason:        "",
	}
}

func (writer *indexWriter) checkSnapshot(file *os.File, info os.FileInfo) error {
	after, err := file.Stat()
	if err != nil {
		return fmt.Errorf("check indexed transcript: %w", err)
	}

	if stampFile(after) != stampFile(info) {
		writer.checkpoint.Complete = false
	}

	return nil
}

func (writer *indexWriter) current() *bufferedConversation {
	if !writer.open {
		resumed := writer.resume != nil && len(writer.conversations) == 0

		var conversation Conversation

		writer.conversations = append(
			writer.conversations,
			bufferedConversation{
				conversation: conversation,
				parts:        nil,
				tools:        nil,
				files:        nil,
				resumed:      resumed,
				dropped:      false,
			},
		)
		writer.open = true
	}

	return &writer.conversations[len(writer.conversations)-1]
}

func (writer *indexWriter) append(part Excerpt) {
	if !indexedRole(part.Role) {
		return
	}

	if part.Role == RoleToolCall && strings.TrimSpace(part.Text) == "" {
		return
	}

	buffered := writer.current()

	if part.Role == RoleToolCall {
		call := parseToolCall(part.Text)
		for _, name := range call.names {
			if !slices.Contains(buffered.tools, name) {
				buffered.tools = append(buffered.tools, name)
			}
		}

		for _, path := range call.paths {
			if !slices.Contains(buffered.files, path) {
				buffered.files = append(buffered.files, path)
			}
		}

		part.Text = capToolCall(part.Text)
	}

	buffered.parts = append(buffered.parts, part)
}

func (writer *indexWriter) finish(c Conversation) {
	if c.SessionID == "" && !writer.open &&
		(writer.resume == nil || len(writer.conversations) > 0) {
		return
	}

	buffered := writer.current()
	buffered.conversation = c
	buffered.dropped = c.SessionID == ""
	writer.open = false
}

// resumable reports whether this checkpoint can be reused in place: the
// writer must retain the same identity.
func (checkpoint indexCheckpoint) resumable(writer *indexWriter, info os.FileInfo) bool {
	return checkpoint.Complete && checkpoint.Size > 0 && checkpoint.Size <= info.Size() &&
		slices.Equal(checkpoint.HeaderSizes, writer.checkpoint.HeaderSizes) &&
		checkpoint.Identity == writer.checkpoint.Identity && checkpoint.Extra == writer.checkpoint.Extra
}

func (writer *indexWriter) prepareAppendResume(
	ctx context.Context,
	file *os.File,
	job *refreshJob,
	info os.FileInfo,
) error {
	writer.hash = sha256.New()

	writer.headers = readTranscriptHeaders(
		ctx,
		file,
		info.Size(),
		adapters.TranscriptFor(job.source.Harness).RewritableHeaders,
	)
	for _, header := range writer.headers {
		writer.checkpoint.HeaderSizes = append(writer.checkpoint.HeaderSizes, header.size)
	}

	var checkpoint indexCheckpoint
	if job.previous.checkpoint == "" || job.resumeID == 0 {
		return nil
	}

	if err := json.Unmarshal([]byte(job.previous.checkpoint), &checkpoint); err != nil {
		return fmt.Errorf("decode history checkpoint: %w", err)
	}

	if !checkpoint.resumable(writer, info) {
		if !checkpoint.Complete {
			writer.reason = "incomplete checkpoint"
		}

		return nil
	}

	retained, err := writer.verifyBody(ctx, file, checkpoint)
	if err != nil || retained {
		return err
	}

	writer.reason = "rewritten prefix"
	writer.hash.Reset()

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind history: %w", err)
	}

	return nil
}

func (writer *indexWriter) verifyBody(
	ctx context.Context,
	file *os.File,
	checkpoint indexCheckpoint,
) (bool, error) {
	// Verify the entire retained prefix before reusing parsed state. A rewrite
	// followed by an append must not retain stale messages, even with equal edges.
	headerBytes := transcriptHeaderBytes(writer.headers)
	if headerBytes > checkpoint.Size || len(writer.headers) > checkpoint.Lines {
		return false, nil
	}

	if _, err := file.Seek(headerBytes, io.SeekStart); err != nil {
		return false, fmt.Errorf("seek history body: %w", err)
	}

	if err := hashPrefix(ctx, writer.hash, file, checkpoint.Size-headerBytes); err != nil {
		return false, fmt.Errorf("verify history prefix: %w", err)
	}

	if hex.EncodeToString(writer.hash.Sum(nil)) != checkpoint.Digest {
		return false, nil
	}

	writer.resume = &checkpoint

	return true, nil
}

// hashPrefix bounds cancellation latency while verifying retained JSONL bytes.
func hashPrefix(ctx context.Context, digest hash.Hash, file *os.File, size int64) error {
	buffer := make([]byte, min(max(size, 0), hashChunkBytes))

	reader := io.LimitedReader{R: file, N: size}
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("hash history: %w", err)
		}

		reader.N = min(remaining, hashChunkBytes)
		expected := reader.N

		n, err := io.CopyBuffer(digest, &reader, buffer)
		if err == nil && n < expected {
			err = io.EOF
		}

		if err != nil {
			return fmt.Errorf("read history prefix: %w", err)
		}

		remaining -= n
	}

	return nil
}
