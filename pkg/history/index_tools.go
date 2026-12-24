package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zigai/aht/v2/pkg/registry"
)

// sessionCandidate is an indexed conversation that may stand for its session,
// with the path of its history and of that history's parent.
type sessionCandidate struct {
	conversation indexedConversation
	path         string
	parentPath   string
}

// findToolHits records which conversations satisfy the query's tool filters,
// across the whole index when conversations is nil and otherwise only for
// those conversations, whose earlier hits are replaced.
func (index *historyIndex) findToolHits(
	ctx context.Context,
	s *queryPlan,
	conversations []int64,
) error {
	if !s.query.filtersTools() || (conversations != nil && len(conversations) == 0) {
		return nil
	}

	scope, args := "1", []any(nil)
	if conversations != nil {
		scope, args = "conversation_id IN (SELECT value FROM json_each(?))", []any{
			idList(conversations),
		}

		for _, id := range conversations {
			delete(index.toolHits, id)
		}
	}

	if len(s.query.Files) > 0 {
		predicate := strings.TrimSuffix(
			strings.Repeat("instr(path,?)>0 OR ", len(s.query.Files)),
			" OR ",
		)

		filesArgs := slices.Clone(args)
		for _, pattern := range s.query.Files {
			filesArgs = append(filesArgs, pattern)
		}

		if err := index.eachConversationID(
			ctx,
			"SELECT DISTINCT conversation_id FROM conversation_files WHERE "+scope+" AND ("+predicate+")",
			filesArgs,
			func(id int64) {
				hits := index.toolHits[id]
				hits.matchedFiles = true
				index.toolHits[id] = hits
			},
		); err != nil {
			return err
		}
	}

	if len(s.query.Tools) > 0 {
		names, err := json.Marshal(s.query.Tools)
		if err != nil {
			return fmt.Errorf("encode tool filter: %w", err)
		}

		if err := index.eachConversationID(
			ctx,
			"SELECT DISTINCT conversation_id FROM conversation_tools WHERE "+scope+
				" AND name IN (SELECT value FROM json_each(?))",
			append(slices.Clone(args), string(names)),
			func(id int64) {
				hits := index.toolHits[id]
				hits.matchedTools = true
				index.toolHits[id] = hits
			},
		); err != nil {
			return err
		}
	}

	return nil
}

func (index *historyIndex) eachConversationID(
	ctx context.Context,
	query string,
	args []any,
	visit func(int64),
) error {
	return index.eachRow(ctx, query, args, func(scan func(...any) error) error {
		var id int64
		if err := scan(&id); err != nil {
			return err
		}

		visit(id)

		return nil
	})
}

// heldState turns a planned conversation into the state a direct scan
// builds, with the text of every part its excerpts may come from, so grouped
// subagents fold the same way whichever path read them.
func (index *historyIndex) heldState(
	ctx context.Context,
	s *queryPlan,
	c indexedConversation,
) (*transcriptState, error) {
	t := newDatabaseTranscript(c.conversation)
	t.excluded = index.excluded[c.id]
	t.toolHits = index.toolHits[c.id]

	plan := index.plans[c.id]
	if plan == nil {
		return &t, nil
	}

	t.conversationHits = conversationHits{
		count: plan.count,
		hits:  slices.Clone(plan.hits),
		best:  plan.best,
	}
	t.match.MatchingParts = plan.count

	ids := make([]int64, len(plan.excerpts.candidates))
	for i, candidate := range plan.excerpts.candidates {
		ids[i] = candidate.item
	}

	parts, err := index.readParts(ctx, ids)
	if err != nil {
		return nil, err
	}

	for _, candidate := range plan.excerpts.candidates {
		if part, ok := parts[candidate.item]; ok {
			t.excerpts.add(candidate.hits, s.partExcerpt(part))
		}
	}

	return &t, nil
}

// missingParents reads the selected conversations of the given parent
// sessions, each with the exclusions and tool hits of the child histories
// that share its session. A conversation of a top-level history stands for its
// session before one of a child history.
func (index *historyIndex) missingParents(
	ctx context.Context,
	s *queryPlan,
	selects func(Conversation) bool,
	sessions map[registry.Harness][]string,
) ([]*transcriptState, error) {
	var parents []*transcriptState

	for _, harnessID := range slices.Sorted(maps.Keys(sessions)) {
		found, err := index.sessionParents(ctx, s, selects, harnessID, sessions[harnessID])
		if err != nil {
			return nil, err
		}

		parents = append(parents, found...)
	}

	return parents, nil
}

func (index *historyIndex) sessionParents(
	ctx context.Context,
	s *queryPlan,
	selects func(Conversation) bool,
	harnessID registry.Harness,
	sessions []string,
) ([]*transcriptState, error) {
	candidates, err := index.sessionCandidates(ctx, harnessID, sessions)
	if err != nil {
		return nil, err
	}

	chosen := map[string]bool{}

	var parents []*transcriptState

	for _, found := range candidates {
		c := found.conversation.conversation
		if chosen[c.SessionID] || c.ParentSessionID == c.SessionID || !selects(c) {
			continue
		}

		chosen[c.SessionID] = true

		family := []int64{found.conversation.id}
		if found.parentPath == "" {
			if family, err = index.sessionFamilyIDs(
				ctx,
				family,
				harnessID,
				found.path,
				c.SessionID,
			); err != nil {
				return nil, err
			}
		}

		if err := index.findToolHits(ctx, s, family); err != nil {
			return nil, err
		}

		t := newDatabaseTranscript(c)
		for _, id := range family {
			t.excluded = t.excluded || index.excluded[id]
			t.toolHits = t.toolHits.or(index.toolHits[id])
		}

		parents = append(parents, &t)
	}

	return parents, nil
}

// sessionCandidates reads the selected conversations of the sessions, those of
// top-level histories first.
func (index *historyIndex) sessionCandidates(
	ctx context.Context,
	harnessID registry.Harness,
	sessions []string,
) ([]sessionCandidate, error) {
	encoded, err := json.Marshal(sessions)
	if err != nil {
		return nil, fmt.Errorf("encode parent sessions: %w", err)
	}

	var candidates []sessionCandidate

	err = index.eachRow(
		ctx,
		"SELECT c.id,c.metadata,f.path,f.parent_path FROM conversations c JOIN files f ON f.id=c.file_id "+
			"WHERE "+index.sourceFilter+" AND f.harness=? AND c.session IN (SELECT value FROM json_each(?)) "+
			"ORDER BY f.parent_path<>'',c.id",
		append(slices.Clone(index.sourceArgs), string(harnessID), string(encoded)),
		func(scan func(...any) error) error {
			var (
				found    sessionCandidate
				metadata string
			)
			if err := scan(
				&found.conversation.id,
				&metadata,
				&found.path,
				&found.parentPath,
			); err != nil {
				return err
			}

			if err := json.Unmarshal(
				[]byte(metadata),
				&found.conversation.conversation,
			); err != nil {
				return fmt.Errorf("decode indexed parent: %w", err)
			}

			candidates = append(candidates, found)

			return nil
		},
	)
	if err != nil {
		return nil, err
	}

	return candidates, nil
}

// sessionFamilyIDs adds the conversations of a history's child histories
// that share its session, which fold into it.
func (index *historyIndex) sessionFamilyIDs(
	ctx context.Context,
	ids []int64,
	harnessID registry.Harness,
	path string,
	session string,
) ([]int64, error) {
	err := index.eachConversationID(
		ctx,
		"SELECT c.id FROM conversations c JOIN files f ON f.id=c.file_id "+
			"WHERE f.harness=? AND f.parent_path=? AND c.session=?",
		[]any{string(harnessID), path, session},
		func(id int64) { ids = append(ids, id) },
	)

	return ids, err
}

func (index *historyIndex) eachRow(
	ctx context.Context,
	query string,
	args []any,
	visit func(func(...any) error) error,
) (err error) {
	rows, err := index.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return index.failure(fmt.Errorf("query history index: %w", err))
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		if err := visit(rows.Scan); err != nil {
			return fmt.Errorf("read history index: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan history index: %w", err)
	}

	return nil
}
