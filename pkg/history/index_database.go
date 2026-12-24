package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	databaseDeleteChunk  = 500
	maxRetainedPartsCap  = 256
	maxRetainedMetaCap   = 64
	digestDecimalBase    = 10
	digestIntBufferBytes = 24
)

type streamingDatabaseSink struct {
	statements  *partStatements
	fileID      int64
	prevDigests map[string]string
	newDigests  map[string]string
	current     bufferedConversation
	open        bool
	textBytes   int
	wroteAny    bool
	err         error
}

type databaseSourceState struct {
	source                 Source
	path                   string
	stamp                  string
	extra                  string
	db                     *sql.DB
	rawQuery               string
	rowFormat              transcript.RowReader
	currentSessions        map[string]string
	hasSessionFingerprints bool
	readable               bool
	fileSize               int64
	buffer                 *fileIssueBuffer
}

type databaseStoreOutcome struct {
	file        indexedFile
	resumed     bool
	bytesParsed int64
	reason      string
	unchanged   bool
}

type databaseModeResult struct {
	resumed     bool
	bytesParsed int64
	reason      string
	sessions    map[string]string
	digests     map[string]string
}

func newStreamingDatabaseSink(
	statements *partStatements,
	fileID int64,
	prevDigests map[string]string,
	newDigests map[string]string,
) *streamingDatabaseSink {
	var empty bufferedConversation

	return &streamingDatabaseSink{
		statements:  statements,
		fileID:      fileID,
		prevDigests: prevDigests,
		newDigests:  newDigests,
		current:     empty,
		open:        false,
		textBytes:   0,
		wroteAny:    false,
		err:         nil,
	}
}

func (sink *streamingDatabaseSink) part(_ *transcriptState, part Excerpt) {
	if sink.err != nil {
		return
	}

	if !indexedRole(part.Role) {
		return
	}

	if part.Role == RoleToolCall && strings.TrimSpace(part.Text) == "" {
		return
	}

	sink.open = true

	if part.Role == RoleToolCall {
		call := parseToolCall(part.Text)
		for _, name := range call.names {
			if !slices.Contains(sink.current.tools, name) {
				sink.current.tools = append(sink.current.tools, name)
			}
		}

		for _, path := range call.paths {
			if !slices.Contains(sink.current.files, path) {
				sink.current.files = append(sink.current.files, path)
			}
		}

		part.Text = capToolCall(part.Text)
	}

	sink.current.parts = append(sink.current.parts, part)
}

func (sink *streamingDatabaseSink) conversation(ctx context.Context, t *transcriptState) {
	if sink.err != nil {
		sink.reset()
		return
	}

	c := t.match.Conversation
	if c.SessionID == "" {
		sink.reset()
		return
	}

	sink.current.conversation = c

	skip, err := sink.prepareDigestReplace(ctx, c.SessionID)
	if err != nil {
		sink.err = err
		sink.reset()

		return
	}

	if skip {
		sink.reset()
		return
	}

	id, err := sink.statements.upsertConversation(ctx, sink.fileID, 0, sink.current)
	if err != nil {
		sink.err = err
		sink.reset()

		return
	}

	if err := sink.statements.insertParts(ctx, id, sink.current); err != nil {
		sink.err = err
		sink.reset()

		return
	}

	for _, part := range sink.current.parts {
		sink.textBytes += len(part.Text)
	}

	sink.wroteAny = true
	sink.reset()
}

func (sink *streamingDatabaseSink) prepareDigestReplace(
	ctx context.Context,
	sessionID string,
) (bool, error) {
	if sink.newDigests == nil {
		return false, nil
	}

	digest := conversationDigest(sink.current)
	sink.newDigests[sessionID] = digest

	if sink.prevDigests == nil {
		return false, nil
	}

	previous, existed := sink.prevDigests[sessionID]
	if existed && previous == digest {
		return true, nil
	}

	if existed {
		if _, err := sink.statements.deleteSession.ExecContext(
			ctx,
			sink.fileID,
			sessionID,
		); err != nil {
			return false, sink.statements.onFailure(
				fmt.Errorf("replace indexed conversation: %w", err),
			)
		}
	}

	return false, nil
}

func (sink *streamingDatabaseSink) reset() {
	var empty Conversation

	sink.current.conversation = empty
	if cap(sink.current.parts) > maxRetainedPartsCap {
		sink.current.parts = nil
	} else {
		clear(sink.current.parts)
		sink.current.parts = sink.current.parts[:0]
	}

	if cap(sink.current.tools) > maxRetainedMetaCap {
		sink.current.tools = nil
	} else {
		clear(sink.current.tools)
		sink.current.tools = sink.current.tools[:0]
	}

	if cap(sink.current.files) > maxRetainedMetaCap {
		sink.current.files = nil
	} else {
		clear(sink.current.files)
		sink.current.files = sink.current.files[:0]
	}

	sink.open = false
}

func conversationDigest(buffered bufferedConversation) string {
	h := sha256.New()

	var (
		lenBuf [8]byte
		numBuf [digestIntBufferBytes]byte
	)

	writeLenString := func(value string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(value)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(value))
	}
	writeInt64 := func(value int64) {
		encoded := strconv.AppendInt(numBuf[:0], value, digestDecimalBase)
		_, _ = h.Write(encoded)
		_, _ = h.Write([]byte{0})
	}

	c := buffered.conversation
	writeLenString(string(c.Harness))
	writeLenString(c.SessionID)
	writeLenString(c.Path)
	writeLenString(c.Title)
	writeLenString(c.CustomTitle)
	writeLenString(c.AITitle)
	writeLenString(c.Prompt)
	writeLenString(c.CWD)
	writeLenString(c.ProjectRoot)
	writeLenString(c.GitBranch)
	writeLenString(c.Model)
	writeLenString(c.ParentSessionID)
	writeInt64(int64(c.Messages))
	writeInt64(c.CreatedAt.UnixNano())
	writeInt64(c.UpdatedAt.UnixNano())

	writeInt64(int64(len(buffered.parts)))

	for _, part := range buffered.parts {
		writeLenString(string(part.Role))
		writeLenString(part.Text)
		writeLenString(part.MessageID)
		writeInt64(int64(part.Line))
		writeInt64(part.Timestamp.UnixNano())
	}

	writeInt64(int64(len(buffered.tools)))

	for _, tool := range buffered.tools {
		writeLenString(tool)
	}

	writeInt64(int64(len(buffered.files)))

	for _, file := range buffered.files {
		writeLenString(file)
	}

	return hex.EncodeToString(h.Sum(nil))
}

func databaseMetadataDigest(metadata map[string]string) string {
	if len(metadata) == 0 {
		return ""
	}

	h := sha256.New()
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(metadata[key]))
		_, _ = h.Write([]byte{0})
	}

	return hex.EncodeToString(h.Sum(nil))
}

func diffDatabaseSessions(
	previous map[string]string,
	current map[string]string,
) ([]string, []string) {
	var (
		removed []string
		changed []string
	)

	for id := range previous {
		if _, exists := current[id]; !exists {
			removed = append(removed, id)
		}
	}

	for id, fp := range current {
		if old, exists := previous[id]; !exists || old != fp {
			changed = append(changed, id)
		}
	}

	slices.Sort(removed)
	slices.Sort(changed)

	return removed, changed
}

func (index *historyIndex) deleteDatabaseSessions(
	ctx context.Context,
	fileID int64,
	sessions []string,
) error {
	for start := 0; start < len(sessions); start += databaseDeleteChunk {
		end := min(start+databaseDeleteChunk, len(sessions))

		encoded, err := json.Marshal(sessions[start:end])
		if err != nil {
			return fmt.Errorf("encode removed database sessions: %w", err)
		}

		if _, err := index.tx.ExecContext(
			ctx,
			"DELETE FROM conversations WHERE file_id=? AND session IN (SELECT value FROM json_each(?))",
			fileID,
			string(encoded),
		); err != nil {
			return index.failure(fmt.Errorf("remove changed database conversations: %w", err))
		}
	}

	return nil
}

func openDatabaseSourceState(
	ctx context.Context,
	source Source,
	path string,
	stamp string,
	extra string,
) databaseSourceState {
	state := databaseSourceState{
		source:                 source,
		path:                   path,
		stamp:                  stamp,
		extra:                  extra,
		db:                     nil,
		rawQuery:               "",
		rowFormat:              nil,
		currentSessions:        nil,
		hasSessionFingerprints: false,
		readable:               false,
		fileSize:               0,
		buffer:                 newFileIssueBuffer(),
	}
	if info, err := os.Stat(path); err == nil {
		state.fileSize = info.Size()
	}

	db, err := transcript.OpenDatabase(path)
	if err != nil {
		state.buffer.issue(source, path, fmt.Errorf("open history database: %w", err))
		return state
	}

	state.db = db

	rawQuery, rowFormat, err := historySQL(ctx, db, source.Harness)
	if err != nil {
		state.buffer.issue(source, path, err)
		return state
	}

	state.rawQuery = rawQuery
	state.rowFormat = rowFormat
	state.readable = true

	sessions, hasFP, fpErr := readDatabaseSessionFingerprints(ctx, db, source.Harness)
	if fpErr == nil {
		state.currentSessions = sessions
		state.hasSessionFingerprints = hasFP
	}

	return state
}

func (state *databaseSourceState) close() {
	if state.db == nil {
		return
	}

	err := state.db.Close()
	state.db = nil

	if err != nil {
		state.buffer.issue(state.source, state.path, err)
	}
}

func (index *historyIndex) settleDatabase(
	ctx context.Context,
	s *indexScan,
	source Source,
	pending pendingFile,
	status *SourceStatus,
	progress *Progress,
) (settledFile, bool) {
	path := pending.file.path
	settled := settledFile{path: path, changed: false}

	if ctx.Err() != nil {
		return settled, false
	}

	progress.Refresh.Checked++
	status.Files++

	if !pending.file.mayMatchTime(pending.filter) {
		progress.Refresh.Skipped++
		return settled, false
	}

	stamp := databaseStamp(path)
	key := fileKey(source, path)

	if previous, exists := index.files[key]; exists && previous.stamp == stamp {
		progress.Refresh.Unchanged++
		return settled, true
	}

	if index.unavailable != nil {
		s.failure(source, source.Path, index.unavailable)
		return settled, false
	}

	started := time.Now()
	extra := databaseMetadataDigest(s.sourceMetadata)

	dbState := openDatabaseSourceState(ctx, source, path, stamp, extra)
	defer dbState.close()

	parseElapsed := time.Since(started)
	storeStarted := time.Now()

	outcome, err := index.storeDatabase(ctx, s, &dbState)
	if err != nil {
		index.report(s, source, path, err)
		return settled, false
	}

	storeElapsed := time.Since(storeStarted)
	index.files[key] = outcome.file
	index.seen[key] = true

	if outcome.unchanged {
		progress.Refresh.Unchanged++
		return settled, s.mode != scanModeRefresh
	}

	if s.mode == scanModeRefresh {
		index.reportIssues(s, source, outcome.file, nil)
	}

	recordDatabaseRefresh(s, source, path, stamp, outcome, parseElapsed, storeElapsed, progress)

	settled.changed = true

	return settled, s.mode != scanModeRefresh
}

func recordDatabaseRefresh(
	s *indexScan,
	source Source,
	path string,
	stamp string,
	outcome databaseStoreOutcome,
	parseElapsed time.Duration,
	storeElapsed time.Duration,
	progress *Progress,
) {
	writer := newIndexWriter()

	if outcome.resumed {
		var resumeCheckpoint indexCheckpoint

		writer.resume = &resumeCheckpoint
	}

	progress.Refreshed++
	s.refreshed(
		source,
		path,
		refreshResult{
			unchanged: false,
			skipped:   false,
			stamp:     stamp,
			writer:    writer,
			issues:    nil,
			omitted:   0,
			openErr:   nil,
			failure:   nil,
			err:       nil,
			bytes:     outcome.bytesParsed,
			parseTime: parseElapsed,
			reason:    outcome.reason,
		},
		storeElapsed,
		&progress.Refresh,
	)
}

func (index *historyIndex) storeDatabase(
	ctx context.Context,
	s *indexScan,
	dbState *databaseSourceState,
) (databaseStoreOutcome, error) {
	var empty databaseStoreOutcome

	if err := index.beginWrite(ctx); err != nil {
		return empty, err
	}

	current, exists, err := index.storedFile(ctx, dbState.source, dbState.path)
	if err != nil {
		return empty, errors.Join(err, index.rollbackWrite(ctx))
	}

	if exists && current.stamp == dbState.stamp {
		return databaseStoreOutcome{
			file:        current,
			resumed:     false,
			bytesParsed: 0,
			reason:      "",
			unchanged:   true,
		}, index.rollbackWrite(ctx)
	}

	if !exists {
		if current, err = index.addFile(ctx, dbState.source, dbState.path); err != nil {
			return empty, errors.Join(err, index.rollbackWrite(ctx))
		}
	}

	statements, err := index.preparePartStatements(ctx)
	if err != nil {
		return empty, errors.Join(err, index.rollbackWrite(ctx))
	}
	defer func() { _ = statements.close() }()

	modeResult, err := index.applyDatabaseMode(
		ctx,
		s,
		exists,
		current,
		statements,
		dbState,
	)
	if err != nil {
		return empty, errors.Join(err, index.rollbackWrite(ctx))
	}

	if err := ctx.Err(); err != nil {
		return empty, errors.Join(fmt.Errorf("refresh history: %w", err), index.rollbackWrite(ctx))
	}

	dbState.close()

	saved, err := index.finishDatabaseRefresh(ctx, current, dbState, modeResult)
	if err != nil {
		return empty, errors.Join(err, index.rollbackWrite(ctx))
	}

	statements.flushBytes(index)

	if err := index.endWrite(ctx); err != nil {
		return empty, err
	}

	return databaseStoreOutcome{
		file:        saved,
		resumed:     modeResult.resumed,
		bytesParsed: modeResult.bytesParsed,
		reason:      modeResult.reason,
		unchanged:   false,
	}, nil
}

func canIncrementalDatabase(
	readable bool,
	exists bool,
	current indexedFile,
	prevCkpt indexCheckpoint,
	extra string,
) bool {
	return readable && exists && prevCkpt.Complete && prevCkpt.Extra == extra &&
		(current.issues == "[]" || current.issues == "") && current.omitted == 0
}

func (index *historyIndex) applyDatabaseMode(
	ctx context.Context,
	s *indexScan,
	exists bool,
	current indexedFile,
	statements *partStatements,
	dbState *databaseSourceState,
) (databaseModeResult, error) {
	var prevCkpt indexCheckpoint
	if exists && current.checkpoint != "" {
		_ = json.Unmarshal([]byte(current.checkpoint), &prevCkpt)
	}

	canIncremental := canIncrementalDatabase(
		dbState.readable,
		exists,
		current,
		prevCkpt,
		dbState.extra,
	)

	switch {
	case !dbState.readable:
		return index.storeUnreadableDatabase(ctx, current.id, exists, dbState.fileSize)
	case dbState.hasSessionFingerprints && canIncremental && len(prevCkpt.DatabaseSessions) > 0:
		return index.storeDatabaseByFingerprints(
			ctx,
			s,
			current.id,
			statements,
			prevCkpt.DatabaseSessions,
			dbState,
		)
	case !dbState.hasSessionFingerprints && canIncremental && len(prevCkpt.DatabaseDigests) > 0:
		return index.storeDatabaseByDigests(
			ctx,
			s,
			current.id,
			statements,
			prevCkpt.DatabaseDigests,
			dbState,
		)
	default:
		return index.storeDatabaseFull(
			ctx,
			s,
			exists,
			current.id,
			statements,
			dbState,
		)
	}
}

func (index *historyIndex) storeUnreadableDatabase(
	ctx context.Context,
	fileID int64,
	exists bool,
	fileSize int64,
) (databaseModeResult, error) {
	if _, err := index.tx.ExecContext(
		ctx,
		"DELETE FROM conversations WHERE file_id=?",
		fileID,
	); err != nil {
		return databaseModeResult{}, fmt.Errorf("replace indexed conversation: %w", err)
	}

	return databaseModeResult{
		resumed:     false,
		bytesParsed: fileSize,
		reason:      databaseReparseReason(index.rebuilt, exists),
		sessions:    nil,
		digests:     nil,
	}, nil
}

func (index *historyIndex) storeDatabaseByFingerprints(
	ctx context.Context,
	s *indexScan,
	fileID int64,
	statements *partStatements,
	prevSessions map[string]string,
	dbState *databaseSourceState,
) (databaseModeResult, error) {
	removed, changed := diffDatabaseSessions(prevSessions, dbState.currentSessions)
	toDelete := make([]string, 0, len(removed)+len(changed))
	toDelete = append(toDelete, removed...)
	toDelete = append(toDelete, changed...)

	if len(toDelete) > 0 {
		if err := index.deleteDatabaseSessions(ctx, fileID, toDelete); err != nil {
			return databaseModeResult{}, err
		}
	}

	sink := newStreamingDatabaseSink(statements, fileID, nil, nil)
	if len(changed) > 0 {
		reader := newDatabaseStreamParser(s.sourceMetadata, sink)
		reader.forFile(dbState.source, dbState.path, dbState.buffer).scanDatabaseSessions(
			ctx,
			dbState.db,
			dbState.rawQuery,
			dbState.rowFormat,
			changed,
		)

		if sink.err != nil {
			return databaseModeResult{}, sink.err
		}
	}

	return databaseModeResult{
		resumed:     true,
		bytesParsed: int64(sink.textBytes),
		reason:      "changed sessions",
		sessions:    dbState.currentSessions,
		digests:     nil,
	}, nil
}

func (index *historyIndex) storeDatabaseByDigests(
	ctx context.Context,
	s *indexScan,
	fileID int64,
	statements *partStatements,
	prevDigests map[string]string,
	dbState *databaseSourceState,
) (databaseModeResult, error) {
	sink := newStreamingDatabaseSink(
		statements,
		fileID,
		prevDigests,
		make(map[string]string, len(prevDigests)),
	)
	reader := newDatabaseStreamParser(s.sourceMetadata, sink)
	reader.forFile(dbState.source, dbState.path, dbState.buffer).scanDatabaseQuery(
		ctx,
		dbState.db,
		boundedSQLPrefix+dbState.rawQuery+boundedSQLSuffix,
		[]any{maxRecordBytes},
		dbState.rowFormat,
	)

	if sink.err != nil {
		return databaseModeResult{}, sink.err
	}

	var removed []string

	for id := range prevDigests {
		if _, seen := sink.newDigests[id]; !seen {
			removed = append(removed, id)
		}
	}

	if len(removed) > 0 {
		slices.Sort(removed)

		if err := index.deleteDatabaseSessions(ctx, fileID, removed); err != nil {
			return databaseModeResult{}, err
		}
	}

	return databaseModeResult{
		resumed:     true,
		bytesParsed: dbState.fileSize,
		reason:      "changed sessions",
		sessions:    nil,
		digests:     sink.newDigests,
	}, nil
}

func (index *historyIndex) storeDatabaseFull(
	ctx context.Context,
	s *indexScan,
	exists bool,
	fileID int64,
	statements *partStatements,
	dbState *databaseSourceState,
) (databaseModeResult, error) {
	if _, err := index.tx.ExecContext(
		ctx,
		"DELETE FROM conversations WHERE file_id=?",
		fileID,
	); err != nil {
		return databaseModeResult{}, fmt.Errorf("replace indexed conversation: %w", err)
	}

	var newDigests map[string]string
	if !dbState.hasSessionFingerprints {
		newDigests = make(map[string]string)
	}

	sink := newStreamingDatabaseSink(statements, fileID, nil, newDigests)
	reader := newDatabaseStreamParser(s.sourceMetadata, sink)
	reader.forFile(dbState.source, dbState.path, dbState.buffer).scanDatabaseQuery(
		ctx,
		dbState.db,
		boundedSQLPrefix+dbState.rawQuery+boundedSQLSuffix,
		[]any{maxRecordBytes},
		dbState.rowFormat,
	)

	if sink.err != nil {
		return databaseModeResult{}, sink.err
	}

	return databaseModeResult{
		resumed:     false,
		bytesParsed: dbState.fileSize,
		reason:      databaseReparseReason(index.rebuilt, exists),
		sessions:    dbState.currentSessions,
		digests:     sink.newDigests,
	}, nil
}

func newDatabaseStreamParser(
	sourceMetadata map[string]string,
	sink *streamingDatabaseSink,
) *parser {
	return &parser{
		sourceMetadata:   sourceMetadata,
		writer:           nil,
		sink:             sink,
		selected:         func(*transcriptState) bool { return true },
		includeTools:     false,
		includeToolCalls: true,
	}
}

func (index *historyIndex) finishDatabaseRefresh(
	ctx context.Context,
	current indexedFile,
	dbState *databaseSourceState,
	modeResult databaseModeResult,
) (indexedFile, error) {
	issues, omitted := collectBufferedIssues(dbState.buffer)

	writer := newIndexWriter()
	writer.checkpoint.Extra = dbState.extra
	writer.checkpoint.Complete = dbState.readable && len(issues) == 0 && omitted == 0
	writer.checkpoint.DatabaseSessions = modeResult.sessions
	writer.checkpoint.DatabaseDigests = modeResult.digests

	return index.saveRefresh(
		ctx,
		dbState.source,
		dbState.path,
		refreshResult{
			unchanged: false,
			skipped:   false,
			stamp:     dbState.stamp,
			writer:    writer,
			issues:    issues,
			omitted:   omitted,
			openErr:   nil,
			failure:   nil,
			err:       nil,
			bytes:     0,
			parseTime: 0,
			reason:    "",
		},
		current,
	)
}

func collectBufferedIssues(buffer *fileIssueBuffer) ([]Issue, int) {
	var (
		issues  []Issue
		omitted int
	)

	for _, list := range buffer.issues {
		for _, issue := range list {
			var dropped int

			issues, dropped = retainIssue(issues, issue)
			omitted += dropped
		}
	}

	for _, count := range buffer.omitted {
		omitted += count
	}

	return issues, omitted
}

func databaseReparseReason(rebuilt bool, exists bool) string {
	switch {
	case rebuilt:
		return "schema rebuild"
	case !exists:
		return "new file"
	default:
		return "changed file"
	}
}
