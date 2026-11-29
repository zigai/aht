package history

import (
	"cmp"
	"context"
	"slices"

	"github.com/zigai/aht/v2/pkg/registry"
)

// subagentGroup is one held conversation and the held subagents folded into it.
type subagentGroup struct {
	parent   *transcriptState
	children []*transcriptState
	found    bool
}

// hold defers a selected conversation until every history has been read, so
// grouped subagents can fold into their parents first.
func (s *search) hold(t *transcriptState) {
	if !s.selects(t.match.Conversation) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.held = append(s.held, t)
}

// selects reports whether the filters and the registry presence keep c.
func (s *search) selects(c Conversation) bool {
	return c.SessionID != "" && s.accepts(c) &&
		(s.query.Presence == "" || presence(s.registryStates(c)) == s.query.Presence)
}

// groupSubagents folds each held subagent into the held conversation of its
// parent session, following nested subagents to the outermost parent, and
// admits every remaining conversation. Parents the scan did not hold, because
// no history of theirs matched, are read from the index when there is one. A
// subagent whose parent is not selected stays a conversation of its own.
func (s *search) groupSubagents(ctx context.Context, index *historyIndex) error {
	held := s.held
	s.held = nil

	if len(held) == 0 {
		return nil
	}

	scanned := len(held)

	if index != nil {
		var err error
		if held, err = s.readParents(ctx, index, held); err != nil {
			return err
		}
	}

	groups := make([]subagentGroup, len(held))
	for i, t := range held {
		groups[i] = subagentGroup{parent: t, children: nil, found: i < scanned}
	}

	parents := parentCandidates(held)
	for i, t := range held {
		if root := rootParent(held, parents, i); root != i {
			groups[root].children = append(groups[root].children, t)
			groups[i].parent = nil
		}
	}

	for _, group := range groups {
		if group.parent == nil || (!group.found && len(group.children) == 0) {
			continue
		}

		slices.SortStableFunc(group.children, func(a, b *transcriptState) int {
			return cmp.Or(
				cmp.Compare(a.match.Conversation.Path, b.match.Conversation.Path),
				cmp.Compare(a.match.Conversation.SessionID, b.match.Conversation.SessionID),
			)
		})

		for _, child := range group.children {
			group.parent.absorb(child, s.query.Excerpts)
		}

		s.admit(ctx, group.parent)
	}

	return nil
}

// readParents appends the parents of held subagents that no held
// conversation stands for. Each round reads the parents of the previous
// round's subagents; a session asked for once is never asked for again, so
// rounds end.
func (s *search) readParents(
	ctx context.Context,
	index *historyIndex,
	held []*transcriptState,
) ([]*transcriptState, error) {
	asked := map[string]bool{}

	for {
		missing := missingParentSessions(held, asked)
		if len(missing) == 0 {
			return held, nil
		}

		parents, err := index.missingParents(ctx, &s.queryPlan, s.selects, missing)
		if err != nil {
			return nil, err
		}

		held = append(held, parents...)
	}
}

// parentCandidates indexes held conversations by harness and session. A
// conversation that names its own session as its parent, like a workflow
// agent sharing its session's ID, can never be a parent. A conversation without
// a parent session is preferred, then the first history path.
func parentCandidates(held []*transcriptState) map[string][]int {
	candidates := map[string][]int{}

	for i, t := range held {
		c := t.match.Conversation
		if c.ParentSessionID == c.SessionID {
			continue
		}

		key := sessionKey(c.Harness, c.SessionID)
		candidates[key] = append(candidates[key], i)
	}

	for _, positions := range candidates {
		slices.SortStableFunc(positions, func(a, b int) int {
			first, second := held[a].match.Conversation, held[b].match.Conversation

			return cmp.Or(
				cmp.Compare(subagentRank(first), subagentRank(second)),
				cmp.Compare(first.Path, second.Path),
			)
		})
	}

	return candidates
}

// rootParent follows parent sessions from held[i] to the outermost held
// parent. A conversation in a cycle of parents stays its own root.
func rootParent(held []*transcriptState, candidates map[string][]int, i int) int {
	seen := map[int]bool{i: true}
	root := i

	for {
		c := held[root].match.Conversation
		if c.ParentSessionID == "" {
			return root
		}

		parent := -1

		for _, position := range candidates[sessionKey(c.Harness, c.ParentSessionID)] {
			if position != root {
				parent = position
				break
			}
		}

		if parent < 0 {
			return root
		}

		if seen[parent] {
			return i
		}

		seen[parent] = true
		root = parent
	}
}

// missingParentSessions lists, per harness, the parent sessions of held
// subagents that no held conversation can stand for and that were not asked
// for before, and records them in asked.
func missingParentSessions(
	held []*transcriptState,
	asked map[string]bool,
) map[registry.Harness][]string {
	candidates := parentCandidates(held)
	missing := map[registry.Harness][]string{}

	for _, t := range held {
		c := t.match.Conversation

		key := sessionKey(c.Harness, c.ParentSessionID)
		if c.ParentSessionID == "" || asked[key] {
			continue
		}

		if positions := candidates[key]; len(positions) > 1 ||
			len(positions) == 1 && held[positions[0]] != t {
			continue
		}

		asked[key] = true

		missing[c.Harness] = append(missing[c.Harness], c.ParentSessionID)
	}

	return missing
}

func subagentRank(c Conversation) int {
	if c.ParentSessionID == "" {
		return 0
	}

	return 1
}

func sessionKey(h registry.Harness, session string) string {
	return string(h) + "\x00" + session
}
