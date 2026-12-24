package history

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"

	"github.com/zigai/aht/v2/pkg/harness"
	"github.com/zigai/aht/v2/pkg/pathmatch"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	defaultExcerpts = 3
	// defaultExcerptRunes is the excerpt window when Query.ExcerptRunes is zero.
	defaultExcerptRunes = 240
	maxQueryBytes       = 4096
	maxRecordBytes      = transcript.MaxRecordBytes
	maxIssues           = 100
)

const (
	// SortUpdated orders by most recent activity first.
	SortUpdated Sort = "updated"
	// SortCreated orders by most recently started conversation first.
	SortCreated Sort = "created"
	// SortMatches orders by most matching message parts first. Search only.
	SortMatches Sort = "matches"
	// SortMessages orders by most user and assistant messages first.
	SortMessages Sort = "messages"
	// SortRelevance orders by Match.Score, highest first. Search only.
	SortRelevance Sort = "relevance"
)

const (
	_ scanMode = iota
	scanModeSearch
	scanModeList
	scanModeRefresh
)

var (
	ErrInvalidQuery = errors.New("invalid history query")
	// ErrIncomplete means some history could not be searched. The result may still
	// contain matches and structured diagnostics; callers must inspect both.
	ErrIncomplete         = errors.New("history search incomplete")
	ErrUnsupportedHarness = errors.New("local history reader unavailable for this harness")
	ErrInvalidSource      = errors.New("history source path must not be empty")
	// ErrIndexUnavailable reports that the disposable index could not be used.
	// Search, List, and Read fall back to scanning native history unless NoRefresh
	// is set; Refresh fails, and Stream fails once it has yielded a match.
	ErrIndexUnavailable = errors.New("history index unavailable")
	errRecordSize       = transcript.ErrRecordSize
	errUnknownFormat    = transcript.ErrUnknownFormat
)

// Source identifies a harness's transcript directory, transcript file, or native
// SQLite database. Explicit sources replace default discovery, allowing custom
// profiles and exports.
type Source struct {
	Harness registry.Harness `json:"harness"`
	Path    string           `json:"path"`
}

// Sort orders results. The zero value orders by most recently updated conversation.
type Sort string

// Filter selects conversations by native metadata. Every set field must match.
// Dirs and ExcludeDirs match recorded working directories or workspace roots and
// their descendants. ExcludeHarnesses skips harnesses even when Harnesses names
// them; ExcludeSessionIDs drops conversations whose SessionID equals one exactly.
// ExcludeSubagents drops conversations with a ParentSessionID; GroupSubagents
// instead folds each into the selected conversation of its parent session,
// whose metadata then represents the group, and keeps a subagent whose parent
// is not selected as its own conversation. They cannot be combined.
// Files keeps conversations whose tool calls name a path containing any
// pattern, case-insensitively; Tools keeps conversations that invoked any of
// the named tools, compared case-insensitively. Both look at tool calls only,
// never at tool output.
// Since keeps conversations active at or after Since; Until keeps conversations
// started at or before Until; conversations with no effective timestamps never
// match a time bound. GitBranch matches exactly; Model matches a
// case-insensitive substring. Presence is PresenceLive or PresenceGone and is
// evaluated against Registry, an optional snapshot also used for live-state
// enrichment; its absence means unknown.
//
// NoRefresh reads the existing index as it is, without refreshing changed files
// or falling back to scanning native history. A missing or unusable index
// returns ErrIndexUnavailable, and searches of tool output are invalid because
// the index holds no tool output.
type Filter struct {
	Harnesses         []registry.Harness `json:"harnesses,omitempty"`
	ExcludeHarnesses  []registry.Harness `json:"exclude_harnesses,omitempty"`
	ExcludeSessionIDs []string           `json:"exclude_session_ids,omitempty"`
	ExcludeSubagents  bool               `json:"exclude_subagents,omitempty"`
	GroupSubagents    bool               `json:"group_subagents,omitempty"`
	Dirs              []string           `json:"dirs,omitempty"`
	ExcludeDirs       []string           `json:"exclude_dirs,omitempty"`
	Files             []string           `json:"files,omitempty"`
	Tools             []string           `json:"tools,omitempty"`
	Since             time.Time          `json:"since,omitzero"`
	Until             time.Time          `json:"until,omitzero"`
	GitBranch         string             `json:"git_branch,omitempty"`
	Model             string             `json:"model,omitempty"`
	MinMessages       int                `json:"min_messages,omitempty"`
	Presence          registry.Presence  `json:"presence,omitempty"`
	NoRefresh         bool               `json:"no_refresh,omitempty"`
	Registry          []registry.Session `json:"-"`
	IgnoreHarnesses   []registry.Harness `json:"-"`
	IgnorePaths       []string           `json:"-"`
}

// Query searches conversation text. A conversation matches when every term
// matches at least one selected message part and no Exclude term matches any.
// Each AnyGroups group is one more required term that any of its alternatives
// satisfies. Any instead requires at least one term; SameMessage requires
// every term, including each group, to match one message part, and
// MatchingParts then counts only such parts. Any cannot be combined with
// SameMessage or AnyGroups. Without a Role, or with RoleAll, terms and
// exclusions also match the conversation's titles, so a conversation can match
// through its titles alone, without excerpts.
//
// IncludeTools also searches tool calls and tool output; IncludeToolCalls
// searches tool calls without their output. RoleTool selects both halves,
// RoleToolCall only calls, and RoleToolOutput only output. The searchable text
// of one tool call is at most its first 512 bytes, cut on a rune boundary.
//
// Terms are literal and case-insensitive with Unicode case folding unless
// CaseSensitive is set. Regex treats terms and exclusions as Go regular
// expressions, with Go case folding unless CaseSensitive is set; Word requires
// matches to start and end at word boundaries.
//
// Excerpts caps excerpts per conversation; zero means three. Several terms
// select the excerpts that cover the most terms, in conversation order.
// ExcerptRunes sizes each excerpt window; zero means 240. Limit zero returns all
// matches; positive values keep the first Limit matches in Sort order and set
// Result.Truncated when more conversations matched.
type Query struct {
	Filter

	// Text is one more term; Harness selects one more harness.
	Text             string           `json:"text"`
	Harness          registry.Harness `json:"harness,omitempty"`
	Terms            []string         `json:"terms"`
	AnyGroups        [][]string       `json:"any_groups,omitempty"`
	Exclude          []string         `json:"exclude,omitempty"`
	Any              bool             `json:"any,omitempty"`
	SameMessage      bool             `json:"same_message,omitempty"`
	Regex            bool             `json:"regex"`
	Word             bool             `json:"word"`
	Role             Role             `json:"role,omitempty"`
	IncludeTools     bool             `json:"include_tools"`
	IncludeToolCalls bool             `json:"include_tool_calls,omitempty"`
	CaseSensitive    bool             `json:"case_sensitive"`
	Excerpts         int              `json:"excerpts,omitempty"`
	ExcerptRunes     int              `json:"excerpt_runes,omitempty"`
	Sort             Sort             `json:"sort,omitempty"`
	Limit            int              `json:"limit"`
}

// ListQuery lists conversations selected by Filter. Limit and Sort behave as in
// Query; SortMatches and SortRelevance are invalid.
type ListQuery struct {
	Filter

	Sort  Sort `json:"sort,omitempty"`
	Limit int  `json:"limit"`
}

// Catalog reads Sources, or default local sources when Sources is nil.
// A non-nil empty Sources slice searches nothing. IndexPath selects the disposable
// SQLite index; empty uses aht/history-v1.sqlite under [os.UserCacheDir].
// Progress, when set, is called from one goroutine at a time while sources are
// scanned; it must return quickly.
type Catalog struct {
	Sources   []Source
	IndexPath string
	Progress  func(Progress)
}

// Progress reports scanning of one source. Total counts the history files
// discovered in Source, Done those inspected so far, and Refreshed those whose
// index entries were rebuilt because the native history changed. Waiting reports
// index lock contention instead of source progress.
type Progress struct {
	Source           Source       `json:"source"`
	Done             int          `json:"done"`
	Total            int          `json:"total"`
	Refreshed        int          `json:"refreshed"`
	Refresh          RefreshStats `json:"refresh"`
	IndexUnavailable bool         `json:"index_unavailable,omitempty"`
	Waiting          bool         `json:"waiting,omitempty"`
}

// Conversation identifies native history, including histories never seen by AHT.
// Path is the transcript or database, not an AHT registry path. Title is the
// harness's native display name and Prompt the first meaningful user prompt,
// normalized and clipped. Messages counts user and assistant message parts.
// Unknown metadata is omitted; for file transcripts UpdatedAt falls back to
// modification time when neither timestamp is recorded.
type Conversation struct {
	Harness     registry.Harness `json:"harness"`
	SessionID   string           `json:"session_id"`
	Path        string           `json:"path"`
	Title       string           `json:"title,omitempty"`
	CustomTitle string           `json:"custom_title,omitempty"`
	AITitle     string           `json:"ai_title,omitempty"`
	Prompt      string           `json:"prompt,omitempty"`
	CWD         string           `json:"cwd,omitempty"`
	ProjectRoot string           `json:"project_root,omitempty"`
	GitBranch   string           `json:"git_branch,omitempty"`
	Model       string           `json:"model,omitempty"`
	// ParentSessionID names the session that spawned a subagent conversation.
	ParentSessionID string    `json:"parent_session_id,omitempty"`
	Messages        int       `json:"messages"`
	CreatedAt       time.Time `json:"created_at,omitzero"`
	UpdatedAt       time.Time `json:"updated_at,omitzero"`
}

// Span is a byte range of Excerpt.Text that matched a query term.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Excerpt is a bounded window around the first match in a message. Spans holds
// ordered, merged byte ranges inside Text that matched query terms. Line is a
// one-based JSONL line or document message position, or zero for databases.
// MessageID is native when available. Path names the history the excerpt came
// from when it is not the conversation's own Path, as for a folded child or
// subagent history; Line counts lines of that history.
// Reasoning and system text are excluded.
type Excerpt struct {
	Role      Role      `json:"role"`
	Text      string    `json:"text"`
	Spans     []Span    `json:"spans,omitempty"`
	MessageID string    `json:"message_id,omitempty"`
	Line      int       `json:"line,omitempty"`
	Timestamp time.Time `json:"timestamp,omitzero"`
	Path      string    `json:"path,omitempty"`
}

// RegistryState is evidence from the caller's registry snapshot, not a fresh process
// probe. Several tracked incarnations may refer to one historical conversation.
type RegistryState struct {
	RegistryID string            `json:"registry_id"`
	Presence   registry.Presence `json:"presence"`
	UpdatedAt  time.Time         `json:"updated_at"`
}

// Match is one selected conversation. Search fills Excerpts and MatchingParts,
// the number of message parts matching the query (all terms under SameMessage);
// List leaves them empty.
// Score is set only by searches sorted by SortRelevance: it grows with the
// distinct terms matched, terms matched together in one part, terms matched in
// titles, and, with diminishing returns, matching parts relative to the
// conversation's length. ResumeCommand is the harness's native resume argv, to
// run in Conversation.CWD; it is empty when the harness cannot resume by
// identity. No RegistryStates entries mean presence is unknown, not that the
// conversation has terminated.
type Match struct {
	Conversation   Conversation    `json:"conversation"`
	Excerpts       []Excerpt       `json:"excerpts"`
	MatchingParts  int             `json:"matching_parts"`
	Score          float64         `json:"score,omitempty"`
	ResumeCommand  []string        `json:"resume_command,omitempty"`
	RegistryStates []RegistryState `json:"live"`
}

// SourceStatus reports a source's coverage. Files counts inspected transcript
// files/databases.
type SourceStatus struct {
	Source Source `json:"source"`
	Status Status `json:"status"`
	Files  int    `json:"files"`
}

// Issue identifies an unreadable, invalid, or bounded source. It never contains
// transcript content. IsRecord marks one malformed or oversized record skipped
// inside an otherwise searched history; record issues alone never make a search
// incomplete. Diagnostics are bounded; additional issues are counted.
type Issue struct {
	Source   Source `json:"source"`
	Path     string `json:"path"`
	Message  string `json:"message"`
	IsRecord bool   `json:"record,omitempty"`
}

// Result may include partial matches even when an error reports ErrIncomplete.
// Truncated means more conversations matched than Limit allowed. Sources
// distinguishes skipped, missing, and unsupported histories from searched ones.
type Result struct {
	Matches          []Match         `json:"matches"`
	Sources          []SourceStatus  `json:"sources"`
	Issues           []Issue         `json:"issues"`
	OmittedIssues    int             `json:"omitted_issues"`
	Truncated        bool            `json:"truncated"`
	Refresh          []SourceRefresh `json:"refresh,omitempty"`
	Reparsed         []ReparsedFile  `json:"reparsed,omitempty"`
	IndexUnavailable bool            `json:"index_unavailable,omitempty"`
}

type scanMode int

type search struct {
	scanEnvironment
	queryPlan

	mu               sync.Mutex
	index            *historyIndex
	indexErr         error
	metadataFailures map[string]bool
	toolsFailures    map[string]bool
	stream           func(Match) bool
	stopped          bool
	matched          int
	failures         int
	recent           matchHeap
	held             []*transcriptState
	result           Result
	last             *lastMessage
}

type lastMessage struct {
	session string
	role    Role
	message Excerpt
	found   bool
}

type scanEnvironment struct {
	explicitSources bool
	sourceMetadata  map[string]string
	progress        func(Progress)
	registry        map[registry.Harness]*registryLookup
}

// queryPlan is one scan's query. sessionPrefix, when set, keeps only
// conversations whose session ID starts with it.
type queryPlan struct {
	mode          scanMode
	query         Query
	terms         []matcher
	prefilter     *bytePrefilter
	exclude       []matcher
	sessionPrefix string
}

type retainedMatch struct {
	Match

	indexID int64
}

// matchHeap holds the best Limit matches. The root is the least preferred
// match under the result ordering, so a full heap drops it in O(log limit) and
// memory stays O(limit) however many conversations match.
type matchHeap struct {
	items   []retainedMatch
	compare func(a, b Match) int
}

func (h *matchHeap) Len() int { return len(h.items) }

// Less orders the root at the least preferred match: [heap.Pop] yields the match
// a result limit would drop first.
func (h *matchHeap) Less(
	i int,
	j int,
) bool {
	return h.compare(h.items[j].Match, h.items[i].Match) < 0
}

func (h *matchHeap) Swap(i int, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }

func (h *matchHeap) Push(value any) {
	match, ok := value.(retainedMatch)
	if !ok {
		panic("history: matchHeap holds only retainedMatch values")
	}

	h.items = append(h.items, match)
}

func (h *matchHeap) Pop() any {
	last := len(h.items) - 1
	value := h.items[last]
	h.items = h.items[:last]

	return value
}

// Validate checks the filter without reading any history.
func (f Filter) Validate() error {
	for _, id := range slices.Concat(f.Harnesses, f.ExcludeHarnesses) {
		if _, err := harness.Parse(string(id)); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidQuery, err)
		}
	}

	if f.MinMessages < 0 {
		return fmt.Errorf("%w: minimum messages must be nonnegative", ErrInvalidQuery)
	}

	if f.ExcludeSubagents && f.GroupSubagents {
		return fmt.Errorf(
			"%w: excluding and grouping subagents select different results; choose one",
			ErrInvalidQuery,
		)
	}

	if err := validateTermText(slices.Concat(f.Files, f.Tools)); err != nil {
		return err
	}

	if !f.Since.IsZero() && !f.Until.IsZero() && f.Until.Before(f.Since) {
		return fmt.Errorf("%w: until precedes since", ErrInvalidQuery)
	}

	switch f.Presence {
	case "", registry.PresenceLive, registry.PresenceGone:
		return nil
	case registry.PresenceUnknown:
	}

	return fmt.Errorf("%w: invalid presence %q; choose live or gone", ErrInvalidQuery, f.Presence)
}

func (q Query) Validate() error {
	q = q.combined()
	if err := q.validate(); err != nil {
		return err
	}

	if _, err := compileTerms(q); err != nil {
		return err
	}

	_, err := compileMatchers(q.Exclude, q)

	return err
}

// combined folds Text into Terms and Harness into Harnesses.
func (q Query) combined() Query {
	if q.Text != "" {
		q.Terms = slices.Concat([]string{q.Text}, q.Terms)
		q.Text = ""
	}

	if q.Harness != "" {
		q.Harnesses = slices.Concat(q.Harnesses, []registry.Harness{q.Harness})
		q.Harness = ""
	}

	return q
}

// Validate checks the list contract without reading any history.
func (q ListQuery) Validate() error {
	if err := q.Filter.Validate(); err != nil {
		return err
	}

	if q.Limit < 0 {
		return fmt.Errorf("%w: limit must be nonnegative (0 means unlimited)", ErrInvalidQuery)
	}

	return validateSort(q.Sort, false)
}

func (q ListQuery) searchQuery() Query {
	return Query{
		Filter:           q.Filter,
		Text:             "",
		Harness:          "",
		Terms:            nil,
		AnyGroups:        nil,
		Exclude:          nil,
		Any:              false,
		SameMessage:      false,
		Regex:            false,
		Word:             false,
		Role:             "",
		IncludeTools:     false,
		IncludeToolCalls: false,
		CaseSensitive:    false,
		Excerpts:         0,
		ExcerptRunes:     0,
		Sort:             q.Sort,
		Limit:            q.Limit,
	}
}

func validateTermText(terms []string) error {
	for _, term := range terms {
		if strings.TrimSpace(term) == "" {
			return fmt.Errorf("%w: provide nonempty text", ErrInvalidQuery)
		}

		if len(term) > maxQueryBytes {
			return fmt.Errorf("%w: text exceeds 4096 bytes", ErrInvalidQuery)
		}
	}

	return nil
}

func validateRole(role Role) error {
	if role != "" && !role.Valid() {
		return fmt.Errorf(
			"%w: invalid role %q; choose user, agent, assistant, context, tool, tool-call, tool-output, or all",
			ErrInvalidQuery,
			role,
		)
	}

	return nil
}

func validateSort(sort Sort, search bool) error {
	switch sort {
	case "", SortUpdated, SortCreated, SortMessages:
		return nil
	case SortMatches, SortRelevance:
		if search {
			return nil
		}
	}

	return fmt.Errorf("%w: invalid sort %q", ErrInvalidQuery, sort)
}

// Search refreshes changed histories and searches the local index, or only
// searches it with Filter.NoRefresh. Tool output queries scan selected native
// histories without storing tool output. An unusable index falls back to a
// direct scan unless NoRefresh is set. Sources and files retain discovery order. Matches
// are ordered by Query.Sort. Cancellation returns the partial result and the
// context error. Each call is independent; simultaneous calls are safe if callers
// do not mutate input slices.
func (c Catalog) Search(ctx context.Context, query Query) (Result, error) {
	var s search

	s.mode = scanModeSearch
	s.query = query

	return c.run(ctx, &s)
}

// List returns conversations selected by the filter as matches without
// excerpts, refreshing the index like Search.
func (c Catalog) List(ctx context.Context, query ListQuery) (Result, error) {
	var s search

	s.mode = scanModeList
	s.query = query.searchQuery()

	return c.run(ctx, &s)
}

// Stream calls yield with each matching conversation in scan order rather than
// Sort order. Returning false stops further yields. The returned Result carries
// coverage and diagnostics but no matches. Sort and Limit must be zero.
func (c Catalog) Stream(ctx context.Context, query Query, yield func(Match) bool) (Result, error) {
	if query.Limit != 0 || query.Sort != "" {
		return Result{
			Matches:          []Match{},
			Sources:          []SourceStatus{},
			Issues:           []Issue{},
			OmittedIssues:    0,
			Truncated:        false,
			Refresh:          nil,
			Reparsed:         nil,
			IndexUnavailable: false,
		}, fmt.Errorf(
			"%w: streamed searches report matches in discovery order without sort or limit",
			ErrInvalidQuery,
		)
	}

	var s search

	s.mode = scanModeSearch
	s.query = query
	s.stream = yield

	return c.run(ctx, &s)
}

// LastMessage returns the last message with role, user or assistant, of the
// conversation sessionID in the catalog's sources. It reads the sources
// directly instead of the index, in source scan order; name the conversation's
// transcript as the only source to read just that file. Text parts sharing a
// nonempty message ID are joined with newlines. found is false when the
// conversation has no such message or is not in the sources.
func (c Catalog) LastMessage(
	ctx context.Context,
	sessionID string,
	role Role,
) (Excerpt, bool, error) {
	var none Excerpt
	if sessionID == "" || (role != RoleUser && role != RoleAssistant) {
		return none, false, fmt.Errorf(
			"%w: a last message needs a session and the role user or assistant",
			ErrInvalidQuery,
		)
	}

	var (
		everything ListQuery
		s          search
	)

	s.mode = scanModeList
	s.query = everything.searchQuery()
	s.last = &lastMessage{session: sessionID, role: role, message: none, found: false}

	sources, err := c.begin(ctx, &s)
	if err != nil {
		return none, false, err
	}

	err = s.runDirect(ctx, sources)

	return s.last.message, s.last.found, err
}

// Refresh brings the disposable index up to date with the catalog's sources
// without searching, then compacts what it wrote. It returns
// ErrIndexUnavailable when the index cannot be used.
// Completed and partial refreshes publish RefreshStatus when the index remains
// usable. A status write failure is returned without undoing committed changes.
func (c Catalog) Refresh(ctx context.Context) (Result, error) {
	var s search

	s.mode = scanModeRefresh

	sources, err := c.begin(ctx, &s)
	if err != nil || len(sources) == 0 {
		return s.finalize(ctx), err
	}

	index, err := openHistoryIndex(ctx, c.IndexPath, s.indexSources(sources), s.waitingForIndex)
	if err != nil {
		s.result.IndexUnavailable = errors.Is(err, ErrIndexUnavailable)
		return s.finalize(ctx), err
	}

	s.index = index
	runErr := s.runIndexed(ctx, sources)
	maintainErr := maintainRefreshed(ctx, index, runErr)
	closeErr := index.close(ctx)
	s.index = nil
	s.result.IndexUnavailable = errors.Is(runErr, ErrIndexUnavailable) ||
		errors.Is(maintainErr, ErrIndexUnavailable)
	result := s.finalize(ctx)

	var statusErr error
	if ctx.Err() == nil && closeErr == nil && s.indexErr == nil && index.unavailable == nil &&
		!result.IndexUnavailable &&
		(runErr == nil || errors.Is(runErr, ErrIncomplete)) {
		statusErr = c.saveRefreshStatus(ctx, result, errors.Is(runErr, ErrIncomplete))
	}

	return result, errors.Join(runErr, maintainErr, closeErr, statusErr)
}

// maintainRefreshed compacts a usable index after a refresh that completed,
// even with unreadable histories.
func maintainRefreshed(ctx context.Context, index *historyIndex, runErr error) error {
	if ctx.Err() == nil && !errors.Is(runErr, ErrIndexUnavailable) &&
		(runErr == nil || errors.Is(runErr, ErrIncomplete)) {
		return index.maintain(ctx)
	}

	return nil
}

func (c Catalog) run(ctx context.Context, s *search) (Result, error) {
	sources, err := c.begin(ctx, s)
	if err != nil {
		return s.finalize(ctx), err
	}

	if len(sources) == 0 {
		return s.finalize(ctx), nil
	}

	if s.query.NoRefresh {
		err = c.searchSnapshot(ctx, s, sources)
	} else {
		err = c.searchIndexed(ctx, s, sources)
	}

	return s.finalize(ctx), err
}

// searchIndexed searches through the disposable index and falls back to the
// direct scan when the index is unavailable, either at open time or while
// refreshing a source. A failed attempt is discarded before the fallback so
// partially indexed matches cannot be reported twice. A streamed search cannot
// retract matches it already reported, so it fails instead of falling back
// once anything was streamed.
func (c Catalog) searchIndexed(ctx context.Context, s *search, sources []Source) error {
	index, err := openHistoryIndex(ctx, c.IndexPath, s.indexSources(sources), s.waitingForIndex)
	if err != nil {
		if !errors.Is(err, ErrIndexUnavailable) {
			return err
		}

		s.result.IndexUnavailable = true

		return s.runDirect(ctx, sources)
	}

	s.index = index
	runErr := s.runIndexed(ctx, sources)
	closeErr := index.close(ctx)
	s.index = nil

	if isIndexContentFailure(runErr) {
		runErr = indexUnavailable(runErr)
	}

	if errors.Is(runErr, ErrIndexUnavailable) {
		s.result.IndexUnavailable = true
		if s.stream != nil && s.matched > 0 {
			return runErr
		}
		// The index is unusable, so its own close error is irrelevant.
		s.reset()
		s.result.IndexUnavailable = true

		return s.runDirect(ctx, sources)
	}

	return errors.Join(runErr, closeErr)
}

// searchSnapshot answers from the committed index without discovering or
// refreshing native history. It never falls back to a direct scan, which would
// read the native history the caller chose not to read.
func (c Catalog) searchSnapshot(ctx context.Context, s *search, sources []Source) error {
	index, err := openIndexReader(ctx, c.IndexPath, s.indexSources(sources), s.waitingForIndex)
	if err != nil {
		s.result.IndexUnavailable = errors.Is(err, ErrIndexUnavailable)
		return err
	}

	s.index = index

	runErr := index.loadScope(ctx, &s.queryPlan)
	if runErr == nil {
		runErr = s.runIndexed(ctx, sources)
	}

	closeErr := index.close(ctx)
	s.index = nil

	if isIndexContentFailure(runErr) {
		runErr = indexUnavailable(runErr)
	}

	s.result.IndexUnavailable = errors.Is(runErr, ErrIndexUnavailable)

	return errors.Join(runErr, closeErr)
}

func (s *search) waitingForIndex() {
	var progress Progress

	progress.Waiting = true
	s.report(progress)
}

// begin validates the query, resolves the sources to scan, and clears the result
// every path records into. Sources are deduplicated so repeating one cannot
// duplicate its conversations.
func (c Catalog) begin(ctx context.Context, s *search) ([]Source, error) {
	s.explicitSources = c.Sources != nil
	s.progress = c.Progress
	s.reset()

	if err := s.prepare(); err != nil {
		return nil, err
	}

	sources := c.Sources
	if sources == nil {
		var err error

		sources, err = DefaultSources()
		if err != nil {
			return nil, err
		}
	}

	sources = dedupeSources(sources)

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("search history: %w", err)
	}

	return sources, nil
}

func (s *search) runIndexed(ctx context.Context, sources []Source) error {
	scanErr := s.forEachSource(ctx, sources)
	if err := ctx.Err(); err != nil {
		scanErr = errors.Join(scanErr, fmt.Errorf("search history: %w", err))
	}

	var commitErr error
	if scanErr == nil {
		commitErr = s.index.commit(ctx)
	}

	var groupErr, excerptErr error
	if s.mode != scanModeRefresh {
		groupErr = s.groupSubagents(ctx, s.index)
		excerptErr = s.readRetained(ctx, s.index)
	}

	return errors.Join(
		scanErr,
		s.indexErr,
		commitErr,
		groupErr,
		excerptErr,
		ctx.Err(),
		s.resultError(),
	)
}

// indexSources mirrors native discovery's path spelling: directory walks keep
// their selected root, whereas explicit files resolve symlinks before indexing.
func (s *search) indexSources(sources []Source) []Source {
	selected := make([]Source, 0, len(sources))
	for _, source := range sources {
		if _, ok := s.selectSource(source); !ok || source.Path == "" {
			continue
		}

		selected = append(selected, source)
		if info, err := os.Stat(source.Path); err == nil && !info.IsDir() {
			if resolved, err := resolveSymlinkFile(
				source.Path,
			); err == nil &&
				resolved != source.Path {
				selected = append(selected, Source{Harness: source.Harness, Path: resolved})
			}
		}
	}

	return selected
}

func (s *search) runDirect(ctx context.Context, sources []Source) error {
	if err := s.forEachSource(ctx, sources); err != nil {
		return err
	}

	return errors.Join(s.groupSubagents(ctx, nil), ctx.Err(), s.resultError())
}

// forEachSource scans every selected source in input order. Sources the query
// does not select are reported as skipped coverage; when no source at all was
// selected, each skip also becomes an issue so the search reports incomplete
// coverage instead of silently succeeding with nothing searched.
func (s *search) forEachSource(ctx context.Context, sources []Source) error {
	skipped := make([]Issue, 0, len(sources))
	selected := 0

	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("search history: %w", err)
		}

		if s.halted() {
			return nil
		}

		reason, ok := s.selectSource(source)
		if ok {
			selected++

			s.scanSource(ctx, source)

			continue
		}

		s.result.Sources = append(
			s.result.Sources,
			SourceStatus{Source: source, Status: StatusSkipped, Files: 0},
		)
		skipped = append(
			skipped,
			Issue{Source: source, Path: source.Path, Message: reason, IsRecord: false},
		)
	}

	if selected == 0 && len(sources) > 0 {
		for _, issue := range skipped {
			s.recordIssue(issue)
		}
	}

	return nil
}

func (s *search) prepare() error {
	if err := s.queryPlan.compile(); err != nil {
		return err
	}

	s.prepareRegistry()
	s.recent.compare = resultOrder(s.query.Sort)

	return nil
}

func (s *queryPlan) compile() error {
	if err := s.validate(); err != nil {
		return err
	}

	s.query = s.query.combined()

	var err error
	if s.query.Harnesses, err = uniqueHarnesses(s.query.Harnesses); err != nil {
		return err
	}

	if s.query.ExcludeHarnesses, err = uniqueHarnesses(s.query.ExcludeHarnesses); err != nil {
		return err
	}

	if err := s.absolutePaths(); err != nil {
		return err
	}

	s.applyDefaults()

	s.terms, err = compileTerms(s.query)
	if err != nil {
		return err
	}

	s.exclude, err = compileMatchers(s.query.Exclude, s.query)
	if err != nil {
		return err
	}

	// Grouping subagents needs every selected conversation, including parents
	// whose own histories cannot match a term.
	if s.mode == scanModeSearch && !s.query.GroupSubagents {
		s.prefilter = newBytePrefilter(s.terms, s.query.Any)
	}

	return nil
}

// applyDefaults resolves role aliases and zero excerpt settings.
func (s *queryPlan) applyDefaults() {
	q := &s.query
	switch q.Role {
	case RoleAgent:
		q.Role = RoleAssistant
	case RoleTool, RoleToolOutput:
		q.IncludeTools = true
	case RoleToolCall:
		q.IncludeToolCalls = true
	case "", RoleUser, RoleAssistant, RoleContext, RoleAll:
	}

	if q.Excerpts == 0 {
		q.Excerpts = defaultExcerpts
	}

	if q.ExcerptRunes == 0 {
		q.ExcerptRunes = defaultExcerptRunes
	}
}

func (s *queryPlan) validate() error {
	switch s.mode {
	case scanModeSearch:
		return s.query.validate()
	case scanModeList:
		return (ListQuery{Filter: s.query.Filter, Sort: s.query.Sort, Limit: s.query.Limit}).Validate()
	case scanModeRefresh:
	}

	return nil
}

func uniqueHarnesses(ids []registry.Harness) ([]registry.Harness, error) {
	harnesses := make([]registry.Harness, 0, len(ids))
	for _, id := range ids {
		parsed, err := harness.Parse(string(id))
		if err != nil {
			return nil, fmt.Errorf("normalize history harness: %w", err)
		}

		if !slices.Contains(harnesses, parsed) {
			harnesses = append(harnesses, parsed)
		}
	}

	return harnesses, nil
}

func (s *queryPlan) absolutePaths() error {
	directories := make([]string, 0, len(s.query.Dirs))
	for _, dir := range s.query.Dirs {
		path, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("search directory: %w", err)
		}

		if !slices.Contains(directories, path) {
			directories = append(directories, path)
		}
	}

	s.query.Dirs = directories

	excluded := make([]string, 0, len(s.query.ExcludeDirs))
	for _, dir := range s.query.ExcludeDirs {
		path, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("exclude directory: %w", err)
		}

		excluded = append(excluded, path)
	}

	s.query.ExcludeDirs = excluded
	s.query.Files = normalizeToolFilter(s.query.Files)
	s.query.Tools = normalizeToolFilter(s.query.Tools)

	return nil
}

// reset clears the result state so a discarded attempt cannot leak matches,
// coverage, or diagnostics into the next one.
func (s *search) reset() {
	s.matched = 0
	s.failures = 0
	s.recent.items = nil
	s.held = nil
	s.indexErr = nil
	s.stopped = false
	s.result.Matches = []Match{}
	s.result.Sources = []SourceStatus{}
	s.result.Issues = []Issue{}
	s.result.OmittedIssues = 0
	s.result.Truncated = false
	s.result.Refresh = nil
	s.result.Reparsed = nil
	s.result.IndexUnavailable = false
	s.metadataFailures = nil
	s.toolsFailures = nil
}

// selectSource reports whether the source is selected and, when it is not, the
// reason recorded in the skipped coverage and diagnostics.
func (s *search) selectSource(source Source) (string, bool) {
	if slices.Contains(s.query.ExcludeHarnesses, source.Harness) {
		return fmt.Sprintf("source skipped: harness %q is excluded", source.Harness), false
	}

	if len(s.query.Harnesses) > 0 {
		if !slices.Contains(s.query.Harnesses, source.Harness) {
			return fmt.Sprintf(
				"source skipped: harness %q is not among the requested harnesses",
				source.Harness,
			), false
		}

		return "", true
	}

	if slices.Contains(s.query.IgnoreHarnesses, source.Harness) {
		return fmt.Sprintf(
			"source skipped: harness %q is excluded by the ignore list",
			source.Harness,
		), false
	}

	return "", true
}

func (s *search) issue(source Source, path string, err error) {
	s.recordIssue(Issue{Source: source, Path: path, Message: err.Error(), IsRecord: false})
}

func (s *search) recordIssue(issue Issue) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !issue.IsRecord {
		s.failures++
	}

	var omitted int

	s.result.Issues, omitted = retainIssue(s.result.Issues, issue)
	s.result.OmittedIssues += omitted
}

func retainIssue(issues []Issue, issue Issue) ([]Issue, int) {
	if len(issues) < maxIssues {
		return append(issues, issue), 0
	}

	last := 0
	for position := range issues {
		if compareIssues(issues[position], issues[last]) > 0 {
			last = position
		}
	}

	if compareIssues(issue, issues[last]) < 0 {
		issues[last] = issue
	}

	return issues, 1
}

func (s *search) reportIssues(path string, issues []Issue, omitted int, selected map[string]bool) {
	s.reportScopedIssues(
		&fileIssueBuffer{
			issues:   map[string][]Issue{path: issues},
			omitted:  map[string]int{path: omitted},
			selected: selected,
			parents:  nil,
		},
	)
}

func (s *search) reportScopedIssues(buffer *fileIssueBuffer) {
	for child, parent := range buffer.parents {
		buffer.selected[child] = buffer.selected[parent]
	}

	omitted := 0
	for path := range buffer.issues {
		omitted += s.reportFileIssues(buffer, path)
	}

	s.mu.Lock()
	s.result.OmittedIssues += omitted
	s.mu.Unlock()
}

func (s *search) reportFileIssues(buffer *fileIssueBuffer, path string) int {
	issues := buffer.issues[path]
	selected := buffer.selected[path]
	omitted := 0

	recordsSelected := s.recordIssuesSelected(selected)
	if recordsSelected {
		omitted = buffer.omitted[path]
	}

	for _, issue := range issues {
		matches := selected

		if issue.IsRecord && !recordsSelected {
			continue
		}

		if !issue.IsRecord {
			if s.toolsFailures[issue.Path] {
				continue
			}

			if s.metadataFailures != nil {
				s.mu.Lock()
				s.metadataFailures[issue.Path] = true
				s.mu.Unlock()
			}

			matches = s.fileIssueSelected(issue.Source, issue.Path)
		}

		if s.mode == scanModeRefresh || s.explicitFileSource(issue.Source) || matches {
			s.recordIssue(issue)
		} else {
			omitted++
		}
	}

	return omitted
}

func (s *search) recordIssuesSelected(selected bool) bool {
	return s.metadataFailures == nil && (s.mode != scanModeSearch || selected)
}

func (s *search) issueConversationSelected(c Conversation, matches bool) bool {
	if !s.accepts(c) {
		return false
	}

	if s.mode != scanModeSearch {
		return true
	}

	return matches && (s.query.Presence == "" || presence(s.registryStates(c)) == s.query.Presence)
}

func (s *search) explicitFileSource(source Source) bool {
	if !s.explicitSources {
		return false
	}

	info, err := os.Stat(source.Path)

	return err == nil && !info.IsDir()
}

func (s *search) fileIssueSelected(source Source, path string) bool {
	if s.mode == scanModeRefresh || s.explicitFileSource(source) || s.query.Since.IsZero() {
		return true
	}

	info, err := os.Stat(path)

	return err != nil || !info.ModTime().Before(s.query.Since)
}

func (s *search) fileIssue(source Source, path string, err error) {
	buffer := newFileIssueBuffer()
	buffer.issue(source, path, err)
	s.reportScopedIssues(buffer)
}

// halted reports whether a streaming caller asked to stop.
func (s *search) halted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.stopped
}

func within(path string, parent string) bool {
	if path == "" || parent == "" {
		return false
	}

	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(path))

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// activeUntil and activeSince bound a conversation's native activity, falling
// back to the other timestamp when only one is known.
func activeUntil(c Conversation) time.Time {
	if c.UpdatedAt.IsZero() {
		return c.CreatedAt
	}

	return c.UpdatedAt
}

func activeSince(c Conversation) time.Time {
	if c.CreatedAt.IsZero() {
		return c.UpdatedAt
	}

	return c.CreatedAt
}

func (s *search) accepts(c Conversation) bool {
	return strings.HasPrefix(c.SessionID, s.sessionPrefix) && s.query.Filter.accepts(c)
}

func (f Filter) acceptsDirs(c Conversation) bool {
	if len(f.Dirs) > 0 {
		selected := false

		for _, dir := range f.Dirs {
			if within(c.CWD, dir) || within(c.ProjectRoot, dir) {
				selected = true
				break
			}
		}

		if !selected {
			return false
		}
	}

	for _, dir := range f.ExcludeDirs {
		if within(c.CWD, dir) || within(c.ProjectRoot, dir) {
			return false
		}
	}

	return !pathmatch.MatchAny(f.IgnorePaths, c.CWD, c.ProjectRoot)
}

func (f Filter) acceptsTimes(c Conversation) bool {
	if !f.Since.IsZero() && (activeUntil(c).IsZero() || activeUntil(c).Before(f.Since)) {
		return false
	}

	return f.Until.IsZero() || (!activeSince(c).IsZero() && !activeSince(c).After(f.Until))
}

// presence summarizes registry evidence: live when any tracked incarnation is
// live, gone when every one is gone, and unknown otherwise.
func presence(states []RegistryState) registry.Presence {
	allGone := len(states) > 0
	for _, state := range states {
		if state.Presence == registry.PresenceLive {
			return registry.PresenceLive
		}

		if state.Presence != registry.PresenceGone {
			allGone = false
		}
	}

	if allGone {
		return registry.PresenceGone
	}

	return registry.PresenceUnknown
}

// add accepts a parsed conversation: an index refresh stores it, and a scan
// keeps it when it satisfies every term and no exclusion.
func (s *search) add(ctx context.Context, t *transcriptState) {
	if s.last != nil {
		if t.hasLast && t.match.Conversation.SessionID == s.last.session {
			s.mu.Lock()
			s.last.message, s.last.found = t.last, true
			s.mu.Unlock()
		}

		return
	}

	if s.query.GroupSubagents && s.mode != scanModeRefresh {
		s.hold(t)
		return
	}

	s.admit(ctx, t)
}

// admit keeps a whole conversation, with any histories folded into it, when
// it satisfies the tool filters and, in a search, the query's terms.
func (s *search) admit(ctx context.Context, t *transcriptState) {
	if !s.query.acceptsToolHits(t.toolHits) {
		return
	}

	if s.mode == scanModeSearch {
		titles := s.matchTitle(conversationTitle(t.match.Conversation))
		if t.excluded || !s.qualifies(t.conversationHits, titles) {
			return
		}

		t.match.Excerpts = ownExcerptPaths(
			t.excerpts.pick(s.query.Excerpts),
			t.match.Conversation.Path,
		)
		if s.query.Sort == SortRelevance {
			t.match.Score = s.score(t.conversationHits, titles, t.match.Conversation.Messages)
		}
	}

	s.keep(ctx, t.match, 0)
}

// keep ranks matches that already satisfy the query's terms. Indexed searches
// with a limit pass the index ID so only retained matches load excerpts; direct
// scans pass zero because they already have their excerpts. A positive limit
// never stops the scan: the heap holds the best Limit matches seen so far, and
// Truncated records that more matched.
func (s *search) keep(ctx context.Context, m Match, indexID int64) {
	if s.mode == scanModeRefresh || m.Conversation.SessionID == "" {
		return
	}

	if !s.accepts(m.Conversation) {
		return
	}

	states := s.registryStates(m.Conversation)
	if s.query.Presence != "" && presence(states) != s.query.Presence {
		return
	}

	m.RegistryStates = states

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return
	}

	s.matched++
	if s.stream != nil {
		enriched := []Match{m}
		enrich(ctx, enriched)

		if !s.stream(enriched[0]) {
			s.stopped = true
		}

		return
	}

	s.retain(m, indexID)
}

func (s *search) retain(m Match, indexID int64) {
	if s.query.Limit == 0 {
		s.result.Matches = append(s.result.Matches, m)
		return
	}

	if s.recent.Len() < s.query.Limit {
		heap.Push(&s.recent, retainedMatch{Match: m, indexID: indexID})
	} else if s.recent.compare(m, s.recent.items[0].Match) < 0 {
		s.recent.items[0] = retainedMatch{Match: m, indexID: indexID}
		heap.Fix(&s.recent, 0)
	}

	if s.matched > s.query.Limit {
		s.result.Truncated = true
	}
}

// finalize orders the accepted matches and returns the result. Call it once per
// search on every path that returns a result; Matches is always non-nil.
func (s *search) finalize(ctx context.Context) Result {
	var ordered []Match
	if s.query.Limit > 0 {
		ordered = make([]Match, len(s.recent.items))
		for i := range s.recent.items {
			ordered[i] = s.recent.items[i].Match
		}
	} else {
		ordered = make([]Match, len(s.result.Matches))
		copy(ordered, s.result.Matches)
	}

	slices.SortStableFunc(ordered, resultOrder(s.query.Sort))
	slices.SortFunc(s.result.Issues, compareIssues)

	if ctx.Err() == nil {
		enrich(ctx, ordered)
	}

	s.result.Matches = ordered

	return s.result
}

func compareIssues(first Issue, second Issue) int {
	return cmp.Or(
		cmp.Compare(first.Source.Harness, second.Source.Harness),
		cmp.Compare(first.Path, second.Path),
		cmp.Compare(first.Message, second.Message),
	)
}

// resultOrder orders matches by the requested key, then by most recently updated
// conversation, creation time, harness, path, and session ID. Zero timestamps
// sort last because no real timestamp precedes them.
func resultOrder(sort Sort) func(a, b Match) int {
	return func(a, b Match) int {
		if order := sortKeyOrder(sort, a, b); order != 0 {
			return order
		}

		if order := b.Conversation.UpdatedAt.Compare(a.Conversation.UpdatedAt); order != 0 {
			return order
		}

		if order := b.Conversation.CreatedAt.Compare(a.Conversation.CreatedAt); order != 0 {
			return order
		}

		if order := cmp.Compare(a.Conversation.Harness, b.Conversation.Harness); order != 0 {
			return order
		}

		if order := cmp.Compare(a.Conversation.Path, b.Conversation.Path); order != 0 {
			return order
		}

		return cmp.Compare(a.Conversation.SessionID, b.Conversation.SessionID)
	}
}

// sortKeyOrder compares the requested key alone, most first.
func sortKeyOrder(sort Sort, a Match, b Match) int {
	switch sort {
	case SortRelevance:
		return cmp.Compare(b.Score, a.Score)
	case SortCreated:
		return b.Conversation.CreatedAt.Compare(a.Conversation.CreatedAt)
	case SortMatches:
		return cmp.Compare(b.MatchingParts, a.MatchingParts)
	case SortMessages:
		return cmp.Compare(b.Conversation.Messages, a.Conversation.Messages)
	case "", SortUpdated:
	}

	return 0
}

// dedupeSources canonicalizes each source path and removes later sources with
// the same harness and path, preserving first-seen order. Repeating a source must
// not duplicate its conversations, its coverage, or its share of a result limit.
// An empty path is left alone so it still reports ErrInvalidSource rather than
// silently resolving to the working directory, and a path that cannot be made
// absolute keeps its cleaned form; deduplication itself never fails.
func dedupeSources(sources []Source) []Source {
	unique := make([]Source, 0, len(sources))

	seen := make(map[Source]struct{}, len(sources))
	for _, source := range sources {
		key := source
		if source.Path != "" {
			absolute, err := filepath.Abs(source.Path)
			if err != nil {
				absolute = filepath.Clean(source.Path)
			}

			source.Path = absolute
			key.Path = registry.CanonicalPath(absolute)
		}

		if _, ok := seen[key]; ok {
			continue
		}

		seen[key] = struct{}{}

		unique = append(unique, source)
	}

	return unique
}

func (s *search) resultError() error {
	if s.failures == 0 {
		return nil
	}

	for _, source := range s.result.Sources {
		if source.Status == StatusUnsupported && (s.explicitSources || len(s.query.Harnesses) > 0) {
			return errors.Join(ErrIncomplete, ErrUnsupportedHarness)
		}
	}

	return ErrIncomplete
}

// readRetained hydrates only the final heap after every selected history has
// been checked. Failed or canceled reads cannot expose metadata-only matches.
func (s *search) readRetained(ctx context.Context, index *historyIndex) error {
	if s.mode != scanModeSearch || s.query.scansToolOutput() {
		return nil
	}

	retained := s.recent.items
	s.recent.items = nil

	for _, match := range retained {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read retained excerpts: %w", err)
		}

		if match.indexID == 0 {
			s.recent.items = append(s.recent.items, match)
			continue
		}

		if err := index.readExcerpts(ctx, &s.queryPlan, match.indexID, &match.Match); err != nil {
			// Re-run native discovery to preserve source coverage and diagnostics
			// if the deferred index read fails after the source walk has finished.
			return indexUnavailable(err)
		}

		s.recent.items = append(s.recent.items, match)
	}

	return nil
}

func (s *search) reportIndexError(source Source, path string, err error) {
	if errors.Is(err, ErrIndexUnavailable) {
		s.indexErr = errors.Join(s.indexErr, err)
		return
	}

	s.fileIssue(source, path, err)
}

// validate checks the public query contract without reading any history.
func (q Query) validate() error {
	q = q.combined()
	if err := q.Filter.Validate(); err != nil {
		return err
	}

	if len(q.Terms) == 0 && len(q.AnyGroups) == 0 {
		return fmt.Errorf("%w: provide at least one search term", ErrInvalidQuery)
	}

	for _, group := range q.AnyGroups {
		if len(group) == 0 {
			return fmt.Errorf("%w: provide at least one term in each any-of group", ErrInvalidQuery)
		}
	}

	if err := validateTermText(
		slices.Concat(slices.Concat(q.AnyGroups...), q.Terms, q.Exclude),
	); err != nil {
		return err
	}

	if q.Limit < 0 {
		return fmt.Errorf("%w: limit must be nonnegative (0 means unlimited)", ErrInvalidQuery)
	}

	if err := q.validateOperators(); err != nil {
		return err
	}

	if err := validateSort(q.Sort, true); err != nil {
		return err
	}

	return validateRole(q.Role)
}

func (q Query) validateOperators() error {
	if q.Excerpts < 0 {
		return fmt.Errorf("%w: excerpts must be nonnegative", ErrInvalidQuery)
	}

	if q.ExcerptRunes < 0 {
		return fmt.Errorf("%w: excerpt length must be nonnegative", ErrInvalidQuery)
	}

	if q.Any && q.SameMessage {
		return fmt.Errorf(
			"%w: any term and same message select different matches; choose one",
			ErrInvalidQuery,
		)
	}

	if q.Any && len(q.AnyGroups) > 0 {
		return fmt.Errorf(
			"%w: any term and any-of groups combine terms differently; choose one",
			ErrInvalidQuery,
		)
	}

	if q.NoRefresh && q.scansToolOutput() {
		return fmt.Errorf(
			"%w: tool output is not indexed, so tool output searches must refresh native history",
			ErrInvalidQuery,
		)
	}

	return nil
}
