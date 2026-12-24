package history

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	defaultReadContext  = 3
	maxListedCandidates = 10
)

var (
	// ErrConversationNotFound means no selected conversation has the requested
	// session ID or starts with it.
	ErrConversationNotFound = errors.New("history conversation not found")
	// ErrAmbiguousSession means a session ID or prefix selects several
	// conversations. The error message lists up to ten candidates and counts the rest.
	ErrAmbiguousSession = errors.New("history session ID is ambiguous")
)

// ReadQuery selects one conversation and a slice of its messages. SessionID is
// an exact session ID or a prefix selecting exactly one conversation; an exact
// match wins over longer IDs sharing the prefix. Harnesses, Registry,
// IgnoreHarnesses, and IgnorePaths behave as in [Filter].
//
// Role selects messages like [Query.Role]: empty selects user and assistant
// messages. IncludeTools, RoleTool, or RoleToolOutput reads the native
// transcript instead of the index, because the index holds no tool output, and
// so does IncludeToolCalls or RoleToolCall unless NoRefresh is set. NoRefresh
// reads the existing index without refreshing it and cannot be combined with
// tool output; tool calls read from the index keep at most their first 512 bytes.
//
// Head and Tail keep the first or last messages; AroundLine keeps Context
// messages, three when zero, on each side of the message on or nearest the
// one-based transcript line; Offset skips messages. AroundFile restricts the
// AroundLine anchor to messages from that history file, which tells a folded
// child history's lines apart from the conversation's own; a relative path is
// also compared after resolving it against the working directory. Head, Tail,
// AroundLine, and Offset select different windows, so at most one may be set.
// Limit caps the returned messages; zero returns the whole window.
//
// Highlight lists literal, case-insensitive texts whose matches fill the Spans
// of every returned message.
type ReadQuery struct {
	SessionID        string             `json:"session_id"`
	Harnesses        []registry.Harness `json:"harnesses,omitempty"`
	Role             Role               `json:"role,omitempty"`
	IncludeTools     bool               `json:"include_tools,omitempty"`
	IncludeToolCalls bool               `json:"include_tool_calls,omitempty"`
	NoRefresh        bool               `json:"no_refresh,omitempty"`
	Highlight        []string           `json:"highlight,omitempty"`
	AroundLine       int                `json:"around_line,omitempty"`
	AroundFile       string             `json:"around_file,omitempty"`
	Context          int                `json:"context,omitempty"`
	Head             int                `json:"head,omitempty"`
	Tail             int                `json:"tail,omitempty"`
	Offset           int                `json:"offset,omitempty"`
	Limit            int                `json:"limit,omitempty"`
	Registry         []registry.Session `json:"-"`
	IgnoreHarnesses  []registry.Harness `json:"-"`
	IgnorePaths      []string           `json:"-"`
}

// ReadResult is one conversation's selected messages in conversation order,
// with child histories that share its session after its own messages.
// Messages carry their full text, except indexed tool calls keep at most their
// first 512 bytes, with match spans only for Highlight, and the Path of the
// history they came from when it is not the conversation's own.
// TotalMessages counts the
// messages the role selects before windowing, StartIndex is the zero-based
// position of the first returned message among them, and Truncated reports
// that fewer than TotalMessages were returned.
type ReadResult struct {
	Conversation   Conversation    `json:"conversation"`
	Messages       []Excerpt       `json:"messages"`
	TotalMessages  int             `json:"total_messages"`
	StartIndex     int             `json:"start_index"`
	Truncated      bool            `json:"truncated"`
	ResumeCommand  []string        `json:"resume_command,omitempty"`
	RegistryStates []RegistryState `json:"live"`
}

type readTarget struct {
	scan    *search
	sources []Source
	match   Match
}

type readCollector struct {
	session string
	plan    *queryPlan
	parts   []Excerpt
}

// Validate checks the read contract without reading any history.
func (q ReadQuery) Validate() error {
	if strings.TrimSpace(q.SessionID) == "" {
		return fmt.Errorf("%w: provide a session ID", ErrInvalidQuery)
	}

	if err := q.filter().Validate(); err != nil {
		return err
	}

	if err := validateRole(q.Role); err != nil {
		return err
	}

	if err := validateTermText(q.Highlight); err != nil {
		return fmt.Errorf("highlight: %w", err)
	}

	for _, count := range []struct {
		name  string
		value int
	}{
		{"around line", q.AroundLine},
		{"context", q.Context},
		{"head", q.Head},
		{"tail", q.Tail},
		{"offset", q.Offset},
		{"limit", q.Limit},
	} {
		if count.value < 0 {
			return fmt.Errorf("%w: %s must be nonnegative", ErrInvalidQuery, count.name)
		}
	}

	return q.validateWindow()
}

func (q ReadQuery) validateWindow() error {
	windows := 0

	for _, set := range []bool{q.Head > 0, q.Tail > 0, q.AroundLine > 0, q.Offset > 0} {
		if set {
			windows++
		}
	}

	if windows > 1 {
		return fmt.Errorf(
			"%w: head, tail, around line, and offset select different messages; choose one",
			ErrInvalidQuery,
		)
	}

	if q.Context > 0 && q.AroundLine == 0 {
		return fmt.Errorf("%w: context needs an around line", ErrInvalidQuery)
	}

	if q.AroundFile != "" && q.AroundLine == 0 {
		return fmt.Errorf("%w: around file needs an around line", ErrInvalidQuery)
	}

	if q.NoRefresh && q.messagePlan().query.scansToolOutput() {
		return fmt.Errorf(
			"%w: tool output is not indexed, so reading it must refresh native history",
			ErrInvalidQuery,
		)
	}

	return nil
}

func (q ReadQuery) filter() Filter {
	var filter Filter

	filter.Harnesses = q.Harnesses
	filter.NoRefresh = q.NoRefresh
	filter.Registry = q.Registry
	filter.IgnoreHarnesses = q.IgnoreHarnesses
	filter.IgnorePaths = q.IgnorePaths

	return filter
}

func (q ReadQuery) messagePlan() *queryPlan {
	plan := new(queryPlan)
	plan.query.Role = q.Role
	plan.query.IncludeTools = q.IncludeTools
	plan.query.IncludeToolCalls = q.IncludeToolCalls
	plan.applyDefaults()

	return plan
}

func (q ReadQuery) window(messages []Excerpt, path string) (int, int, error) {
	total := len(messages)
	start, end := 0, total

	switch {
	case q.Head > 0:
		end = min(q.Head, total)
	case q.Tail > 0:
		start = max(0, total-q.Tail)
	case q.AroundLine > 0 && total > 0:
		anchor, err := q.anchor(messages, path)
		if err != nil {
			return 0, 0, err
		}

		around := cmp.Or(q.Context, defaultReadContext)
		start, end = max(0, anchor-around), min(total, anchor+around+1)
	case q.Offset > 0:
		start = min(q.Offset, total)
	}

	if q.Limit > 0 {
		end = min(end, start+q.Limit)
	}

	return start, end, nil
}

func (q ReadQuery) anchor(messages []Excerpt, path string) (int, error) {
	from := func(Excerpt) bool { return true }

	if q.AroundFile != "" {
		file := filepath.Clean(q.AroundFile)

		resolved := file
		if !filepath.IsAbs(file) {
			if absolute, err := filepath.Abs(file); err == nil {
				resolved = absolute
			}
		}

		from = func(message Excerpt) bool {
			own := filepath.Clean(cmp.Or(message.Path, path))
			return own == file || own == resolved
		}

		if !slices.ContainsFunc(messages, from) {
			return 0, fmt.Errorf(
				"%w: no selected message comes from history %q",
				ErrInvalidQuery,
				q.AroundFile,
			)
		}
	}

	anchor, ok := nearestLine(messages, q.AroundLine, from)
	if !ok {
		return 0, fmt.Errorf(
			"%w: the conversation records no transcript lines to read around",
			ErrInvalidQuery,
		)
	}

	return anchor, nil
}

func nearestLine(messages []Excerpt, line int, from func(Excerpt) bool) (int, bool) {
	best, distance := -1, 0

	for i, message := range messages {
		if message.Line <= 0 || !from(message) {
			continue
		}

		if d := max(message.Line-line, line-message.Line); best < 0 || d < distance {
			best, distance = i, d
		}
	}

	return best, best >= 0
}

// Read returns the messages of one conversation. It resolves the session
// through the index like [Catalog.List], refreshing it unless NoRefresh is set,
// then reads the conversation's indexed messages, or parses only its native
// histories when tools are requested or the index is unavailable. Errors can be
// classified with [errors.Is]: [ErrInvalidQuery], [ErrConversationNotFound],
// [ErrAmbiguousSession], [ErrIndexUnavailable] with NoRefresh, and
// [ErrIncomplete] when the conversation's history cannot be read.
func (c Catalog) Read(ctx context.Context, query ReadQuery) (ReadResult, error) {
	var result ReadResult

	result.Messages = []Excerpt{}

	if err := query.Validate(); err != nil {
		return result, err
	}

	var literal Query

	highlights, err := compileMatchers(query.Highlight, literal)
	if err != nil {
		return result, err
	}

	target, err := c.resolveRead(ctx, query)
	if err != nil {
		return result, err
	}

	plan := query.messagePlan()

	var messages []Excerpt

	// Indexed tool calls keep only their first 512 bytes, so a refreshing
	// read takes them from the native history in full.
	if target.scan.result.IndexUnavailable || plan.query.scansToolOutput() ||
		(plan.query.IncludeToolCalls && !query.NoRefresh) {
		messages, err = target.readTranscripts(ctx, plan)
	} else {
		messages, err = c.readIndexed(ctx, target, plan)
	}

	if err != nil {
		return result, err
	}

	path := target.match.Conversation.Path
	messages = ownExcerptPaths(messages, path)

	start, end, err := query.window(messages, path)
	if err != nil {
		return result, err
	}

	result.Conversation = target.match.Conversation
	result.Messages = slices.Clone(messages[start:end])

	if len(highlights) > 0 {
		for i := range result.Messages {
			result.Messages[i].Spans = spans(result.Messages[i].Text, highlights)
		}
	}

	result.TotalMessages = len(messages)
	result.StartIndex = start
	result.Truncated = end-start < len(messages)
	result.ResumeCommand = target.match.ResumeCommand
	result.RegistryStates = target.match.RegistryStates

	return result, nil
}

func (c Catalog) resolveRead(ctx context.Context, query ReadQuery) (readTarget, error) {
	var target readTarget

	target.scan = new(search)
	target.scan.mode = scanModeList
	target.scan.query = (ListQuery{Filter: query.filter(), Sort: "", Limit: 0}).searchQuery()
	// Only conversations the session ID can pick are listed, so a snapshot
	// read loads just their histories from the index.
	target.scan.sessionPrefix = query.SessionID

	sources, err := c.begin(ctx, target.scan)
	if err != nil {
		return target, err
	}

	target.sources = sources

	var listErr error

	switch {
	case len(sources) == 0:
	case query.NoRefresh:
		listErr = c.searchSnapshot(ctx, target.scan, sources)
	default:
		listErr = c.searchIndexed(ctx, target.scan, sources)
	}

	if listErr != nil && !errors.Is(listErr, ErrIncomplete) {
		return target, listErr
	}

	match, err := pickConversation(target.scan.result.Matches, query.SessionID)
	if err != nil {
		return target, errors.Join(err, listErr)
	}

	// Title lookups read native files, so only the picked conversation is
	// enriched rather than every listed one.
	enriched := []Match{match}
	enrich(ctx, enriched)
	target.match = enriched[0]

	return target, nil
}

func pickConversation(matches []Match, id string) (Match, error) {
	var exact, prefixed []Match

	for _, match := range matches {
		switch session := match.Conversation.SessionID; {
		case session == id:
			exact = append(exact, match)
		case strings.HasPrefix(session, id):
			prefixed = append(prefixed, match)
		}
	}

	candidates := exact
	if len(candidates) == 0 {
		candidates = prefixed
	}

	switch len(candidates) {
	case 0:
		return Match{}, fmt.Errorf(
			"%w: no conversation has session ID %q",
			ErrConversationNotFound,
			id,
		)
	case 1:
		return candidates[0], nil
	}

	slices.SortStableFunc(candidates, resultOrder(SortUpdated))

	shown := min(len(candidates), maxListedCandidates)

	listed := make([]string, 0, shown+1)
	for _, candidate := range candidates[:shown] {
		c := candidate.Conversation
		listed = append(listed, fmt.Sprintf("%s %s (%s)", c.Harness, c.SessionID, c.Path))
	}

	if more := len(candidates) - len(listed); more > 0 {
		listed = append(listed, fmt.Sprintf("and %d more", more))
	}

	return Match{}, fmt.Errorf(
		"%w: %q selects %d conversations: %s; give a longer session ID or select a harness",
		ErrAmbiguousSession,
		id,
		len(candidates),
		strings.Join(listed, ", "),
	)
}

func (target *readTarget) owningSource() (Source, bool) {
	c := target.match.Conversation
	for _, source := range target.sources {
		if source.Harness != c.Harness || source.Path == "" {
			continue
		}

		if within(c.Path, source.Path) {
			return source, true
		}

		if resolved, err := resolveSymlinkFile(source.Path); err == nil && resolved == c.Path {
			return source, true
		}
	}

	return Source{Harness: c.Harness, Path: c.Path}, false
}

func (c Catalog) readIndexed(
	ctx context.Context,
	target readTarget,
	plan *queryPlan,
) (_ []Excerpt, err error) {
	scope := target.sources
	if source, ok := target.owningSource(); ok {
		scope = []Source{source}
	}

	index, err := openIndexReader(
		ctx,
		c.IndexPath,
		target.scan.indexSources(scope),
		target.scan.waitingForIndex,
	)
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, index.close(ctx)) }()

	path := target.match.Conversation.Path
	if err := index.loadFiles(ctx, historyScope{
		clause: "(SELECT * FROM files WHERE harness=?1 AND (path=?2 OR parent_path=?2)) f",
		args:   []any{string(target.match.Conversation.Harness), path},
	}, ""); err != nil {
		return nil, indexUnavailable(err)
	}

	conversations, err := index.sessionFamily(ctx, target.match.Conversation)
	if err != nil {
		return nil, err
	}

	if len(conversations) == 0 {
		return nil, fmt.Errorf(
			"%w: session %q left the history index while it was read",
			ErrConversationNotFound,
			target.match.Conversation.SessionID,
		)
	}

	return index.readMessages(ctx, conversations, plan.query)
}

func (index *historyIndex) sessionFamily(ctx context.Context, c Conversation) ([]int64, error) {
	owner, ok := index.files[fileKey(Source{Harness: c.Harness, Path: ""}, c.Path)]
	if !ok {
		return nil, nil
	}

	files := []indexedFile{owner}

	if parent := adapters.TranscriptFor(c.Harness).Parent; parent != nil {
		var children []indexedFile

		for _, file := range index.files {
			if file.harness == string(c.Harness) && file.id != owner.id &&
				adapters.TranscriptFor(c.Harness).Format(file.path) != transcript.FormatDatabase &&
				parent(file.path) == c.Path {
				children = append(children, file)
			}
		}

		slices.SortFunc(
			children,
			func(a, b indexedFile) int { return cmp.Compare(a.path, b.path) },
		)
		files = append(files, children...)
	}

	var conversations []int64

	for _, file := range files {
		found, err := index.sessionConversations(ctx, file.id, c.SessionID)
		if err != nil {
			return nil, err
		}

		conversations = append(conversations, found...)
	}

	return conversations, nil
}

func (index *historyIndex) sessionConversations(
	ctx context.Context,
	file int64,
	session string,
) (_ []int64, err error) {
	rows, err := index.conn.QueryContext(
		ctx,
		"SELECT id FROM conversations WHERE file_id=? AND "+
			"json_extract(metadata,'$.session_id')=? ORDER BY id",
		file,
		session,
	)
	if err != nil {
		return nil, index.failure(fmt.Errorf("query indexed session: %w", err))
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	var conversations []int64

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read indexed session: %w", err)
		}

		conversations = append(conversations, id)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan indexed session: %w", err)
	}

	return conversations, nil
}

func (index *historyIndex) readMessages(
	ctx context.Context,
	conversations []int64,
	query Query,
) (_ []Excerpt, err error) {
	ids, err := json.Marshal(conversations)
	if err != nil {
		return nil, fmt.Errorf("encode indexed conversations: %w", err)
	}

	predicate, args := query.rolePredicate("1", nil)

	// Parts and tool calls share one id sequence in transcript order.
	statement := "SELECT j.key,p.id,p.role,p.body,p.message_id,p.line,p.timestamp,f.path " +
		"FROM json_each(?) j JOIN parts p ON p.conversation_id=j.value " +
		"JOIN conversations c ON c.id=j.value JOIN files f ON f.id=c.file_id WHERE " + predicate

	args = append([]any{string(ids)}, args...)

	if query.acceptsRole(RoleToolCall) {
		statement += " UNION ALL SELECT j.key,p.id,'" + string(RoleToolCall) + "',p.body," +
			"p.message_id,p.line,p.timestamp,f.path FROM json_each(?) j " +
			"JOIN tool_calls p ON p.conversation_id=j.value " +
			"JOIN conversations c ON c.id=j.value JOIN files f ON f.id=c.file_id"

		args = append(args, string(ids))
	}

	rows, err := index.conn.QueryContext(ctx, statement+" ORDER BY 1,2", args...)
	if err != nil {
		return nil, index.failure(fmt.Errorf("query indexed messages: %w", err))
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	messages := []Excerpt{}

	for rows.Next() {
		var (
			key, id   int64
			message   Excerpt
			timestamp string
		)
		if err := rows.Scan(
			&key,
			&id,
			&message.Role,
			&message.Text,
			&message.MessageID,
			&message.Line,
			&timestamp,
			&message.Path,
		); err != nil {
			return nil, fmt.Errorf("read indexed message: %w", err)
		}

		message.Timestamp = transcript.ParseNativeTime(timestamp)
		messages = append(messages, message)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan indexed messages: %w", err)
	}

	return messages, nil
}

func (target *readTarget) readTranscripts(ctx context.Context, plan *queryPlan) ([]Excerpt, error) {
	c := target.match.Conversation
	source, _ := target.owningSource()

	info, err := os.Stat(source.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIncomplete, err)
	}

	files := []historyFile{historyFileAt(c.Harness, c.Path)}

	if info.IsDir() {
		target.scan.loadSourceMetadata(source, source.Path, true)

		children, err := target.childHistories(ctx, source)
		if err != nil {
			return nil, err
		}

		files = append(files, children...)
	} else {
		target.scan.loadSourceMetadata(source, c.Path, false)
	}

	collector := &readCollector{session: c.SessionID, plan: plan, parts: []Excerpt{}}
	reader := &parser{
		sourceMetadata:   target.scan.sourceMetadata,
		includeTools:     plan.query.IncludeTools,
		includeToolCalls: plan.query.IncludeToolCalls,
		writer:           nil,
		sink:             collector,
		selected:         func(*transcriptState) bool { return true },
	}

	buffer := newFileIssueBuffer()
	for _, file := range files {
		collector.scan(ctx, reader, source, file, buffer)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read history: %w", err)
	}

	if err := readIssues(buffer); err != nil {
		return nil, err
	}

	return collector.parts, nil
}

func (target *readTarget) childHistories(
	ctx context.Context,
	source Source,
) ([]historyFile, error) {
	c := target.match.Conversation

	parent := adapters.TranscriptFor(c.Harness).Parent
	if parent == nil || historyFileAt(c.Harness, c.Path).database {
		return nil, nil
	}

	root, err := os.OpenRoot(source.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIncomplete, err)
	}

	defer target.scan.closeReader(source, source.Path, root)

	var children []historyFile

	for _, file := range target.scan.walkDirectory(ctx, source, root) {
		if !file.database && file.path != c.Path && parent(file.path) == c.Path {
			children = append(children, historyFileAt(c.Harness, file.path))
		}
	}

	return children, nil
}

func historyFileAt(h registry.Harness, path string) historyFile {
	format := adapters.TranscriptFor(h).Format(path)

	file := historyFile{
		path:       path,
		database:   format == transcript.FormatDatabase,
		compressed: format == transcript.FormatCompressed,
		open:       func() (*os.File, error) { return os.Open(path) },
		stat:       func() (os.FileInfo, error) { return os.Stat(path) },
		children:   nil,
	}
	if file.database {
		file.open = nil
	}

	return file
}

func readIssues(buffer *fileIssueBuffer) error {
	var problems []string

	for _, issues := range buffer.issues {
		for _, issue := range issues {
			if !issue.IsRecord {
				problems = append(problems, issue.Path+": "+issue.Message)
			}
		}
	}

	if len(problems) == 0 {
		return nil
	}

	slices.Sort(problems)

	return fmt.Errorf("%w: %s", ErrIncomplete, strings.Join(problems, "; "))
}

func (collector *readCollector) scan(
	ctx context.Context,
	reader *parser,
	source Source,
	file historyFile,
	buffer *fileIssueBuffer,
) {
	if file.database {
		reader.forFile(source, file.path, buffer).scanDatabase(ctx)
		return
	}

	opened, err := file.open()
	if err != nil {
		buffer.issue(source, file.path, err)
		return
	}

	kept := len(collector.parts)

	parsed := reader.forFile(source, file.path, buffer).scanTranscript(ctx, opened)
	if parsed == nil || parsed.match.Conversation.SessionID != collector.session {
		collector.parts = collector.parts[:kept]
	}

	if err := opened.Close(); err != nil {
		buffer.issue(source, file.path, err)
	}
}

func (collector *readCollector) part(t *transcriptState, part Excerpt) {
	// A transcript may name its session after its first parts; scan drops
	// them once the file proves to belong to another session.
	if session := t.match.Conversation.SessionID; session != "" && session != collector.session {
		return
	}

	if collector.plan.query.acceptsRole(part.Role) {
		part.Path = t.match.Conversation.Path
		collector.parts = append(collector.parts, part)
	}
}

func (*readCollector) conversation(context.Context, *transcriptState) {}

// sessionPrefixSQL selects the conversations whose session ID starts with
// prefix as a range of the indexed session column.
func sessionPrefixSQL(prefix string) (string, []any) {
	upper := []byte(prefix)
	for len(upper) > 0 && upper[len(upper)-1] == 0xff {
		upper = upper[:len(upper)-1]
	}

	if len(upper) == 0 {
		return "c.session>=?", []any{prefix}
	}

	upper[len(upper)-1]++

	return "c.session>=? AND c.session<?", []any{prefix, string(upper)}
}
