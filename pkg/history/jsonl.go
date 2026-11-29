package history

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	scannerInitialBytes = 4096
	promptRunes         = 160
)

var errInvalidRecord = transcript.ErrInvalidRecord

type transcriptHeader struct {
	record transcript.Record
	size   int64
}

type transcriptState struct {
	conversationHits

	excerpts    excerptPool[Excerpt]
	match       Match
	recognized  bool
	excluded    bool
	toolHits    toolHits
	lastMessage string
	projection  string
	last        Excerpt
	hasLast     bool
}

func readTranscriptHeaders(
	ctx context.Context,
	file *os.File,
	size int64,
	kinds []string,
) []transcriptHeader {
	if len(kinds) == 0 {
		return nil
	}

	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, size), scannerInitialBytes)

	var headers []transcriptHeader

	for _, kind := range kinds {
		data, err := readRecordLine(ctx, reader)
		if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
			break
		}

		var record transcript.Record
		if json.Unmarshal(data, &record) != nil || transcript.Str(record, "type") != kind {
			break
		}

		headers = append(headers, transcriptHeader{record: record, size: int64(len(data))})
	}

	return headers
}

func transcriptHeaderBytes(headers []transcriptHeader) int64 {
	var size int64
	for _, header := range headers {
		size += header.size
	}

	return size
}

func newDatabaseTranscript(c Conversation) transcriptState {
	return transcriptState{
		match: Match{
			Conversation:   c,
			Excerpts:       nil,
			MatchingParts:  0,
			Score:          0,
			ResumeCommand:  nil,
			RegistryStates: nil,
		},
		recognized:  true,
		toolHits:    toolHits{files: false, tools: false},
		hits:        nil,
		count:       0,
		best:        0,
		excerpts:    excerptPool[Excerpt]{candidates: nil, kept: nil},
		excluded:    false,
		lastMessage: "",
		projection:  "",
		last: Excerpt{
			Role:      "",
			Text:      "",
			Spans:     nil,
			MessageID: "",
			Line:      0,
			Timestamp: time.Time{},
			Path:      "",
		},
		hasLast: false,
	}
}

func (t *transcriptState) keepLast(part Excerpt) {
	if t.hasLast && part.MessageID != "" && part.MessageID == t.last.MessageID {
		t.last.Text += "\n" + part.Text

		return
	}

	t.last, t.hasLast = part, true
}

// absorb folds the text matches of a child history into t. Conversation
// metadata stays t's own, so filters judge the session its parent recorded.
func (t *transcriptState) absorb(child *transcriptState, excerpts int) {
	t.excluded = t.excluded || child.excluded
	t.toolHits = t.toolHits.or(child.toolHits)

	t.conversationHits.absorb(child.conversationHits)
	t.match.MatchingParts = t.count
	t.excerpts.absorb(&child.excerpts, excerpts)
}

// qualifies reports whether t satisfies the query's terms, through its parts
// or titles, and no exclusion matched.
func (s *queryPlan) transcriptQualifies(t *transcriptState) bool {
	return !t.excluded &&
		s.qualifies(t.conversationHits, s.matchTitle(conversationTitle(t.match.Conversation)))
}

func (s *parser) scanJSONL(
	ctx context.Context,
	source Source,
	path string,
	file *os.File,
	buffer *fileIssueBuffer,
	identifyOnly bool,
) *transcriptState {
	info, err := file.Stat()
	if err != nil {
		buffer.issue(source, path, err)
		return nil
	}

	var t transcriptState
	if err := s.prepareProjection(ctx, source, file, info.Size(), &t); err != nil {
		buffer.issue(source, path, err)
		return nil
	}

	headers := s.transcriptHeaders(ctx, source, file, info.Size())

	t, start, lines := s.jsonlState(source, path, headers, buffer, t.projection)
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		buffer.issue(source, path, fmt.Errorf("seek history records: %w", err))
		return nil
	}
	// A captured file size makes a finite snapshot even while a harness appends.
	input := io.LimitReader(file, info.Size()-start)
	if s.writer != nil {
		input = io.TeeReader(input, s.writer.hash)
	}

	reader := bufio.NewReaderSize(input, scannerInitialBytes)
	lines, records, complete := s.readJSONLLines(
		ctx,
		source,
		path,
		reader,
		&t,
		lines,
		buffer,
		identifyOnly,
	)
	s.replayTranscriptHeaders(ctx, source, &t, headers, buffer)

	if ctx.Err() == nil && !t.identified() && (records > 0 || start > 0) {
		buffer.issue(source, path, errUnknownFormat)
	}

	if s.writer != nil {
		s.writer.finishJSONL(ctx, &t, info, lines, complete)
	}
	// Checkpoints retain native times so append resumes can recompute the fallback
	// and a later native timestamp cannot be masked by an older fallback.
	if c := &t.match.Conversation; c.CreatedAt.IsZero() && c.UpdatedAt.IsZero() {
		c.UpdatedAt = info.ModTime()
	}

	return &t
}

func (s *parser) transcriptHeaders(
	ctx context.Context,
	source Source,
	file *os.File,
	size int64,
) []transcriptHeader {
	if s.writer != nil {
		return s.writer.headers
	}

	return readTranscriptHeaders(
		ctx,
		file,
		size,
		adapters.TranscriptFor(source.Harness).RewritableHeaders,
	)
}

func (s *parser) jsonlState(
	source Source,
	path string,
	headers []transcriptHeader,
	buffer *fileIssueBuffer,
	projection string,
) (transcriptState, int64, int) {
	var current transcriptState

	current.match.Conversation.Harness = source.Harness
	current.match.Conversation.Path = path

	current.projection = projection
	if initialize := adapters.TranscriptFor(source.Harness).Initialize; initialize != nil {
		initialize(s.decoder(source, &current, buffer))
	}

	if s.writer != nil && s.writer.resume != nil {
		checkpoint := s.writer.resume
		current.match.Conversation = checkpoint.Conversation
		current.recognized = checkpoint.Recognized

		return current, checkpoint.Size, checkpoint.Lines
	}

	return current, transcriptHeaderBytes(headers), len(headers)
}

func (s *parser) replayTranscriptHeaders(
	ctx context.Context,
	source Source,
	current *transcriptState,
	headers []transcriptHeader,
	buffer *fileIssueBuffer,
) {
	if record := adapters.TranscriptFor(source.Harness).Record; record != nil {
		decoder := s.decoder(source, current, buffer)
		for number, header := range headers {
			record(ctx, decoder, header.record, number+1)
		}
	}
}

func (writer *indexWriter) finishJSONL(
	ctx context.Context,
	t *transcriptState,
	info os.FileInfo,
	lines int,
	complete bool,
) {
	writer.checkpoint.Conversation = t.match.Conversation
	writer.checkpoint.Recognized = t.recognized
	writer.checkpoint.Complete = complete && ctx.Err() == nil
	writer.checkpoint.Lines = lines
	writer.checkpoint.Size = info.Size()
	writer.checkpoint.Digest = hex.EncodeToString(writer.hash.Sum(nil))
}

func (s *parser) prepareProjection(
	ctx context.Context,
	source Source,
	file *os.File,
	size int64,
	t *transcriptState,
) error {
	if project := adapters.TranscriptFor(source.Harness).Projection; project != nil {
		projection, err := project(ctx, file, size)
		if err != nil {
			return fmt.Errorf("prepare transcript projection: %w", err)
		}

		t.projection = projection
	}

	if s.writer != nil {
		writer := s.writer

		writer.checkpoint.Projection = t.projection
		if writer.resume != nil && writer.resume.Projection != t.projection {
			writer.resume = nil
			writer.hash.Reset()

			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("rewind history projection: %w", err)
			}
		}
	}

	return nil
}

func (s *parser) readJSONLLines(
	ctx context.Context,
	source Source,
	path string,
	reader *bufio.Reader,
	t *transcriptState,
	lines int,
	buffer *fileIssueBuffer,
	identifyOnly bool,
) (int, int, bool) {
	complete := lines > 0
	records := 0
	readerSpec := adapters.TranscriptFor(source.Harness)

	decoder := s.decoder(source, t, buffer)
	for line := lines + 1; !identifyOnly || !t.identified(); line++ {
		data, readErr := readRecordLine(ctx, reader)
		if errors.Is(readErr, io.EOF) || ctx.Err() != nil {
			break
		}

		if readErr != nil {
			lines, complete = line, false
			if buffer.handleLineReadError(source, path, line, readErr) {
				continue
			}

			break
		}

		lines = line

		complete = len(data) > 0 && data[len(data)-1] == '\n'
		if len(strings.TrimSpace(string(data))) == 0 {
			continue
		}

		records++

		if err := decodeJSONLRecord(ctx, readerSpec, decoder, data, line); err != nil {
			buffer.recordProblem(source, path, fmt.Errorf("line %d: %w", line, err))
		}
	}

	return lines, records, complete
}

func decodeJSONLRecord(
	ctx context.Context,
	reader transcript.Reader,
	decoder *transcript.Decoder,
	data []byte,
	line int,
) error {
	if reader.FastRecord != nil && reader.FastRecord(ctx, decoder, data, line) {
		return nil
	}

	var record transcript.Record
	if json.Unmarshal(data, &record) != nil {
		return errInvalidRecord
	}

	if reader.Record != nil {
		reader.Record(ctx, decoder, record, line)
	}

	return nil
}

func readRecordLine(ctx context.Context, reader *bufio.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read history: %w", err)
	}

	chunk, err := reader.ReadSlice('\n')
	if err == nil {
		return chunk, nil
	}

	return readLongRecord(ctx, reader, chunk, err)
}

func readLongRecord(
	ctx context.Context,
	reader *bufio.Reader,
	first []byte,
	readErr error,
) ([]byte, error) {
	data := append([]byte(nil), first...)
	oversized := false

	err := readErr
	for errors.Is(err, bufio.ErrBufferFull) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("read history: %w", ctxErr)
		}

		var chunk []byte

		chunk, err = reader.ReadSlice('\n')
		if !oversized && len(data)+len(chunk) <= maxRecordBytes {
			data = append(data, chunk...)
		} else {
			oversized = true
			data = nil
		}
	}

	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read history line: %w", err)
	}

	if oversized {
		return nil, errRecordSize
	}

	if len(data) > 0 {
		return data, nil
	}

	return nil, io.EOF
}

func (t *transcriptState) identified() bool {
	return t.recognized && t.match.Conversation.SessionID != ""
}

// capture aggregates conversation metadata for every recognized message and then
// either appends it to the index writer or matches it. Metadata is
// mode-independent: IncludeTools filtering belongs to the writer and to
// matchText, never here.
func (s *parser) capture(
	t *transcriptState,
	nativeRole string,
	body string,
	id string,
	line int,
	timestamp time.Time,
) {
	c := &t.match.Conversation
	extendTimes(c, timestamp)

	role := Role(nativeRole)

	switch nativeRole {
	case string(RoleUser):
		injected, typed := transcript.SplitPrompt(body)
		if injected != "" {
			s.capturePart(t, RoleContext, injected, id, line, timestamp)
		}

		body = typed
	case transcript.TypedUserRole:
		role = RoleUser
	case transcript.InjectedUserRole:
		role = RoleContext
	}

	if body == "" && (role == RoleUser || role == RoleContext) {
		return
	}

	t.countMessage(role, id, line)

	if c.Prompt == "" && role == RoleUser {
		c.Prompt = clip(strings.Join(strings.Fields(body), " "), promptRunes)
	}

	s.capturePart(t, role, body, id, line, timestamp)
}

func (s *parser) capturePart(
	t *transcriptState,
	role Role,
	body string,
	id string,
	line int,
	timestamp time.Time,
) {
	s.sink.part(
		t,
		Excerpt{
			Role:      role,
			Text:      body,
			Spans:     nil,
			MessageID: id,
			Line:      line,
			Timestamp: timestamp,
			Path:      "",
		},
	)
}

func extendTimes(c *Conversation, timestamp time.Time) {
	if timestamp.IsZero() {
		return
	}

	if c.CreatedAt.IsZero() || timestamp.Before(c.CreatedAt) {
		c.CreatedAt = timestamp
	}

	if timestamp.After(c.UpdatedAt) {
		c.UpdatedAt = timestamp
	}
}

func (t *transcriptState) countMessage(role Role, id string, line int) {
	if role != RoleUser && role != RoleAssistant {
		return
	}

	if key := id + "\x00" + strconv.Itoa(line); key != t.lastMessage || (id == "" && line == 0) {
		t.lastMessage = key
		t.match.Conversation.Messages++
	}
}

// matchText records which terms match one message part and keeps a bounded
// window around its first match while the part may still become an excerpt.
// Tool parts are skipped unless the query includes tools: this is the only
// place that decision is made for matching, so conversation metadata stays
// independent of IncludeTools.
func (s *queryPlan) matchText(
	t *transcriptState,
	role Role,
	body string,
	id string,
	line int,
	timestamp time.Time,
) {
	if s.skipsPart(t, role) {
		return
	}

	normalized := body
	if !s.query.CaseSensitive {
		normalized = fold(body)
	}

	for _, m := range s.exclude {
		if m.matches(body, normalized) {
			t.excluded = true
			return
		}
	}

	hits, anchor, length, matched := s.partHits(body, normalized)
	if !matched {
		return
	}

	t.record(hits, len(s.terms))

	t.match.MatchingParts = t.count
	if !t.excerpts.wants(hits, s.query.Excerpts) {
		return
	}

	excerpt := s.excerpt(role, body, anchor, length, id, line, timestamp)
	excerpt.Path = t.match.Conversation.Path
	t.excerpts.add(hits, excerpt)
}

// excerpt builds the bounded window of a matching part around its first match.
func (s *queryPlan) excerpt(
	role Role,
	body string,
	anchor int,
	length int,
	id string,
	line int,
	timestamp time.Time,
) Excerpt {
	text := excerptWindow(body, anchor, length, s.query.ExcerptRunes)

	return Excerpt{
		Role:      role,
		Text:      text,
		Spans:     spans(text, s.terms),
		MessageID: id,
		Line:      line,
		Timestamp: timestamp,
		Path:      "",
	}
}

// ownExcerptPaths clears the Path of excerpts that came from the
// conversation's own history.
func ownExcerptPaths(excerpts []Excerpt, path string) []Excerpt {
	for i := range excerpts {
		if excerpts[i].Path == path {
			excerpts[i].Path = ""
		}
	}

	return excerpts
}

func (s *queryPlan) skipsPart(t *transcriptState, role Role) bool {
	if s.mode != scanModeSearch || t.excluded {
		return true
	}

	return !s.query.acceptsRole(role)
}

func excerptWindow(body string, anchor int, needleRunes int, excerptRunes int) string {
	start := max(0, anchor-excerptRunes/4)
	end := max(start+excerptRunes, anchor+needleRunes)
	startByte, endByte := len(body), len(body)

	runeIndex := 0
	for byteOffset := range body {
		if runeIndex == start {
			startByte = byteOffset
		}

		if runeIndex == end {
			endByte = byteOffset
			break
		}

		runeIndex++
	}

	if anchor > runeIndex {
		return excerptWindow(body, runeIndex, needleRunes, excerptRunes)
	}

	excerpt := body[startByte:endByte]
	if !utf8.ValidString(excerpt) {
		excerpt = string([]rune(excerpt))
	}

	prefix, suffix := "", ""
	if startByte > 0 {
		prefix = "…"
	}

	if endByte < len(body) {
		suffix = "…"
	}

	return prefix + excerpt + suffix
}

func clip(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}

	return string(runes[:limit]) + "…"
}

func (buffer *fileIssueBuffer) handleLineReadError(
	source Source,
	path string,
	line int,
	err error,
) bool {
	if errors.Is(err, errRecordSize) {
		buffer.recordProblem(source, path, fmt.Errorf("line %d: %w", line, err))
		return true
	}

	buffer.issue(source, path, fmt.Errorf("line %d: %w", line, err))

	return false
}
