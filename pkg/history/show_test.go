package history_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

type shownMessage struct {
	Role history.Role
	Text string
	Line int
}

var longAnswer = "first answer " + strings.Repeat("detail ", 60)

func showRecord(t *testing.T, record map[string]any) string {
	t.Helper()

	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}

	return string(data) + "\n"
}

func showMessage(t *testing.T, id string, role string, content any) string {
	t.Helper()

	return showRecord(t, map[string]any{
		"type":      "message",
		"id":        id,
		"timestamp": "2026-09-01T10:01:00Z",
		"message":   map[string]any{"role": role, "content": content},
	})
}

func writeShowFile(t *testing.T, path string, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func showFixture(t *testing.T) history.Catalog {
	t.Helper()

	root := t.TempDir()
	session := func(id string) string {
		return showRecord(t, map[string]any{
			"type":      "session",
			"id":        id,
			"cwd":       "/work/show",
			"timestamp": "2026-09-01T10:00:00Z",
		})
	}

	writeShowFile(t, filepath.Join(root, "show.jsonl"), session("show-session")+
		showMessage(
			t,
			"u1",
			"user",
			"<environment_context>sandbox</environment_context>\nfirst question",
		)+
		showMessage(t, "a1", "assistant", longAnswer)+
		showMessage(
			t,
			"t1",
			"toolResult",
			[]map[string]any{{"type": "text", "text": "tool output"}},
		)+
		showMessage(t, "u2", "user", "second question")+
		showMessage(t, "a2", "assistant", "second answer")+
		showMessage(t, "u3", "user", "third question")+
		showMessage(t, "a3", "assistant", "third answer"))
	writeShowFile(t, filepath.Join(root, "extended.jsonl"), session("show-session-extended")+
		showMessage(t, "u1", "user", "extended question"))

	return history.Catalog{
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Progress:  nil,
	}
}

func shown(messages []history.Excerpt) []shownMessage {
	result := make([]shownMessage, len(messages))
	for i, message := range messages {
		result[i] = shownMessage{Role: message.Role, Text: message.Text, Line: message.Line}
	}

	return result
}

func readShow(t *testing.T, catalog history.Catalog, query history.ReadQuery) history.ReadResult {
	t.Helper()

	result, err := catalog.Read(t.Context(), query)
	if err != nil {
		t.Fatalf("Read(%+v) error = %v", query, err)
	}

	return result
}

var (
	contextMessage = shownMessage{
		history.RoleContext,
		"<environment_context>sandbox</environment_context>",
		2,
	}
	firstQuestion   = shownMessage{history.RoleUser, "first question", 2}
	firstAnswer     = shownMessage{history.RoleAssistant, longAnswer, 3}
	toolMessage     = shownMessage{history.RoleToolOutput, "tool output", 4}
	secondQuestion  = shownMessage{history.RoleUser, "second question", 5}
	secondAnswer    = shownMessage{history.RoleAssistant, "second answer", 6}
	thirdQuestion   = shownMessage{history.RoleUser, "third question", 7}
	thirdAnswer     = shownMessage{history.RoleAssistant, "third answer", 8}
	defaultMessages = []shownMessage{
		firstQuestion, firstAnswer, secondQuestion, secondAnswer, thirdQuestion, thirdAnswer,
	}
)

func TestReadSelectsMessagesByRole(t *testing.T) {
	t.Parallel()

	catalog := showFixture(t)

	for _, tt := range []struct {
		name  string
		query history.ReadQuery
		want  []shownMessage
	}{
		{"default", history.ReadQuery{SessionID: "show-session"}, defaultMessages},
		{
			"user",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleUser},
			[]shownMessage{firstQuestion, secondQuestion, thirdQuestion},
		},
		{
			"agent",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleAgent},
			[]shownMessage{firstAnswer, secondAnswer, thirdAnswer},
		},
		{
			"context",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleContext},
			[]shownMessage{contextMessage},
		},
		{
			"all",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleAll},
			append([]shownMessage{contextMessage}, defaultMessages...),
		},
		{
			"include tools",
			history.ReadQuery{SessionID: "show-session", IncludeTools: true},
			[]shownMessage{
				firstQuestion, firstAnswer, toolMessage,
				secondQuestion, secondAnswer, thirdQuestion, thirdAnswer,
			},
		},
		{
			"tool",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleTool},
			[]shownMessage{toolMessage},
		},
		{
			"all with tools",
			history.ReadQuery{SessionID: "show-session", Role: history.RoleAll, IncludeTools: true},
			[]shownMessage{
				contextMessage, firstQuestion, firstAnswer, toolMessage,
				secondQuestion, secondAnswer, thirdQuestion, thirdAnswer,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := readShow(t, catalog, tt.query)
			if diff := cmp.Diff(tt.want, shown(result.Messages)); diff != "" {
				t.Fatalf("messages (-want +got):\n%s", diff)
			}

			if result.TotalMessages != len(tt.want) || result.StartIndex != 0 || result.Truncated {
				t.Fatalf(
					"total=%d start=%d truncated=%v, want %d messages untruncated",
					result.TotalMessages,
					result.StartIndex,
					result.Truncated,
					len(tt.want),
				)
			}
		})
	}
}

func TestReadKeepsConversationMetadataAndMessageFields(t *testing.T) {
	t.Parallel()

	result := readShow(t, showFixture(t), history.ReadQuery{SessionID: "show-session"})

	c := result.Conversation
	if c.SessionID != "show-session" || c.Harness != "pi" || c.CWD != "/work/show" ||
		filepath.Base(c.Path) != "show.jsonl" || len(result.ResumeCommand) == 0 {
		t.Fatalf("conversation = %+v resume = %v", c, result.ResumeCommand)
	}

	first := result.Messages[0]
	if first.MessageID != "u1" || first.Timestamp.IsZero() || len(first.Spans) != 0 {
		t.Fatalf("first message = %+v", first)
	}
}

func TestReadWindows(t *testing.T) {
	t.Parallel()

	catalog := showFixture(t)

	for _, tt := range []struct {
		name      string
		query     history.ReadQuery
		want      []shownMessage
		start     int
		truncated bool
	}{
		{
			"head",
			history.ReadQuery{SessionID: "show-session", Head: 2},
			[]shownMessage{firstQuestion, firstAnswer},
			0, true,
		},
		{
			"head beyond end",
			history.ReadQuery{SessionID: "show-session", Head: 20},
			defaultMessages, 0, false,
		},
		{
			"tail",
			history.ReadQuery{SessionID: "show-session", Tail: 2},
			[]shownMessage{thirdQuestion, thirdAnswer},
			4, true,
		},
		{
			"offset and limit",
			history.ReadQuery{SessionID: "show-session", Offset: 2, Limit: 2},
			[]shownMessage{secondQuestion, secondAnswer},
			2, true,
		},
		{
			"offset beyond end",
			history.ReadQuery{SessionID: "show-session", Offset: 10},
			[]shownMessage{},
			6, true,
		},
		{
			"limit",
			history.ReadQuery{SessionID: "show-session", Limit: 1},
			[]shownMessage{firstQuestion},
			0, true,
		},
		{
			"around a selected line",
			history.ReadQuery{SessionID: "show-session", AroundLine: 6, Context: 1},
			[]shownMessage{secondQuestion, secondAnswer, thirdQuestion},
			2, true,
		},
		{
			// Line 4 holds tool output, which is not selected; lines 3 and 5
			// are equally near, so the earlier message anchors the window.
			"around an unselected line",
			history.ReadQuery{SessionID: "show-session", AroundLine: 4, Context: 1},
			[]shownMessage{firstQuestion, firstAnswer, secondQuestion},
			0, true,
		},
		{
			"around with default context",
			history.ReadQuery{SessionID: "show-session", AroundLine: 7},
			defaultMessages[1:], 1, true,
		},
		{
			"around the first message of a line",
			history.ReadQuery{
				SessionID:  "show-session",
				Role:       history.RoleAll,
				AroundLine: 2,
				Context:    1,
			},
			[]shownMessage{contextMessage, firstQuestion},
			0, true,
		},
		{
			"around past the last line",
			history.ReadQuery{SessionID: "show-session", AroundLine: 99, Context: 1},
			[]shownMessage{thirdQuestion, thirdAnswer},
			4, true,
		},
		{
			"around with limit",
			history.ReadQuery{SessionID: "show-session", AroundLine: 6, Context: 2, Limit: 2},
			[]shownMessage{firstAnswer, secondQuestion},
			1, true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := readShow(t, catalog, tt.query)
			if diff := cmp.Diff(tt.want, shown(result.Messages)); diff != "" {
				t.Fatalf("messages (-want +got):\n%s", diff)
			}

			if result.TotalMessages != len(defaultMessages) && tt.query.Role == "" {
				t.Fatalf("total = %d, want %d", result.TotalMessages, len(defaultMessages))
			}

			if result.StartIndex != tt.start || result.Truncated != tt.truncated {
				t.Fatalf(
					"start=%d truncated=%v, want start=%d truncated=%v",
					result.StartIndex,
					result.Truncated,
					tt.start,
					tt.truncated,
				)
			}
		})
	}
}

func TestReadResolvesSessionIDs(t *testing.T) {
	t.Parallel()

	catalog := showFixture(t)

	for _, tt := range []struct {
		id   string
		want string
	}{
		{"show-session", "show-session"},
		{"show-session-e", "show-session-extended"},
		{"show-session-extended", "show-session-extended"},
	} {
		result := readShow(t, catalog, history.ReadQuery{SessionID: tt.id})
		if result.Conversation.SessionID != tt.want {
			t.Fatalf(
				"Read(%q) session = %q, want %q",
				tt.id,
				result.Conversation.SessionID,
				tt.want,
			)
		}
	}

	_, err := catalog.Read(t.Context(), history.ReadQuery{SessionID: "show"})
	if !errors.Is(err, history.ErrAmbiguousSession) ||
		!strings.Contains(err.Error(), "pi show-session ") ||
		!strings.Contains(err.Error(), "pi show-session-extended ") {
		t.Fatalf("ambiguous prefix error = %v", err)
	}

	_, err = catalog.Read(t.Context(), history.ReadQuery{SessionID: "missing"})
	if !errors.Is(err, history.ErrConversationNotFound) {
		t.Fatalf("missing session error = %v", err)
	}
}

func TestReadHarnessesDisambiguateEqualSessionIDs(t *testing.T) {
	t.Parallel()

	piRoot, claudeRoot := t.TempDir(), t.TempDir()
	writeShowFile(t, filepath.Join(piRoot, "shared.jsonl"), showRecord(t, map[string]any{
		"type": "session", "id": "shared", "cwd": "/work/pi", "timestamp": "2026-09-01T10:00:00Z",
	})+showMessage(t, "u1", "user", "pi question"))
	writeShowFile(
		t,
		filepath.Join(claudeRoot, "shared.jsonl"),
		claudeShowRecord(t, "shared", "user", "claude question"),
	)

	catalog := history.Catalog{
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: piRoot},
			{Harness: registry.Harness("claude"), Path: claudeRoot},
		},
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Progress:  nil,
	}

	_, err := catalog.Read(t.Context(), history.ReadQuery{SessionID: "shared"})
	if !errors.Is(err, history.ErrAmbiguousSession) {
		t.Fatalf("equal session IDs error = %v", err)
	}

	result := readShow(t, catalog, history.ReadQuery{
		SessionID: "shared",
		Harnesses: []registry.Harness{"claude"},
	})
	if result.Conversation.Harness != "claude" || len(result.Messages) != 1 ||
		result.Messages[0].Text != "claude question" {
		t.Fatalf("claude read = %+v", result)
	}
}

func claudeShowRecord(t *testing.T, session string, role string, text string) string {
	t.Helper()

	return showRecord(t, map[string]any{
		"type":      role,
		"sessionId": session,
		"cwd":       "/work/claude",
		"timestamp": "2026-09-01T10:00:00Z",
		"message":   map[string]any{"role": role, "content": text},
	})
}

func TestReadFoldsChildHistoriesOfTheSession(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeShowFile(t, filepath.Join(root, "main.jsonl"),
		claudeShowRecord(t, "main", "user", "deploy the service")+
			claudeShowRecord(t, "main", "assistant", "delegating the search"))
	writeShowFile(t, filepath.Join(root, "main", "subagents", "agent-1.jsonl"),
		claudeShowRecord(t, "main", "user", "helper task")+
			claudeShowRecord(t, "main", "assistant", "helper result"))
	writeShowFile(t, filepath.Join(root, "main", "subagents", "agent-2.jsonl"),
		claudeShowRecord(t, "stray", "user", "stray work"))

	catalog := history.Catalog{
		Sources:   []history.Source{{Harness: registry.Harness("claude"), Path: root}},
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Progress:  nil,
	}
	want := []shownMessage{
		{history.RoleUser, "deploy the service", 1},
		{history.RoleAssistant, "delegating the search", 2},
		{history.RoleUser, "helper task", 1},
		{history.RoleAssistant, "helper result", 2},
	}

	for _, query := range []history.ReadQuery{
		{SessionID: "main"},
		{SessionID: "main", NoRefresh: true},
		{SessionID: "main", IncludeTools: true},
	} {
		result := readShow(t, catalog, query)
		if diff := cmp.Diff(want, shown(result.Messages)); diff != "" {
			t.Fatalf("Read(%+v) messages (-want +got):\n%s", query, diff)
		}

		if filepath.Base(result.Conversation.Path) != "main.jsonl" {
			t.Fatalf("Read(%+v) path = %q", query, result.Conversation.Path)
		}
	}

	for _, query := range []history.ReadQuery{
		{SessionID: "stray"},
		{SessionID: "stray", IncludeTools: true},
	} {
		result := readShow(t, catalog, query)
		if diff := cmp.Diff(
			[]shownMessage{{history.RoleUser, "stray work", 1}},
			shown(result.Messages),
		); diff != "" {
			t.Fatalf("Read(%+v) messages (-want +got):\n%s", query, diff)
		}
	}
}

func TestReadNoRefreshUsesOnlyTheExistingIndex(t *testing.T) {
	t.Parallel()

	catalog := showFixture(t)

	_, err := catalog.Read(
		t.Context(),
		history.ReadQuery{SessionID: "show-session", NoRefresh: true},
	)
	if !errors.Is(err, history.ErrIndexUnavailable) {
		t.Fatalf("unbuilt index error = %v", err)
	}

	readShow(t, catalog, history.ReadQuery{SessionID: "show-session"})

	result := readShow(t, catalog, history.ReadQuery{SessionID: "show-session", NoRefresh: true})
	if diff := cmp.Diff(defaultMessages, shown(result.Messages)); diff != "" {
		t.Fatalf("snapshot messages (-want +got):\n%s", diff)
	}
}

func TestReadWithoutIndexParsesTheTranscript(t *testing.T) {
	t.Parallel()

	catalog := showFixture(t)
	// A directory cannot be opened as the index, so the read falls back to
	// native history.
	catalog.IndexPath = t.TempDir()

	result := readShow(t, catalog, history.ReadQuery{SessionID: "show-session"})
	if diff := cmp.Diff(defaultMessages, shown(result.Messages)); diff != "" {
		t.Fatalf("messages (-want +got):\n%s", diff)
	}
}

func TestReadRejectsInvalidQueries(t *testing.T) {
	t.Parallel()

	catalog := history.Catalog{Sources: []history.Source{}, IndexPath: "", Progress: nil}

	for _, tt := range []struct {
		name  string
		query history.ReadQuery
	}{
		{"empty session", history.ReadQuery{SessionID: " "}},
		{"invalid role", history.ReadQuery{SessionID: "s", Role: "system"}},
		{"invalid harness", history.ReadQuery{SessionID: "s", Harnesses: []registry.Harness{"nope"}}},
		{"head and tail", history.ReadQuery{SessionID: "s", Head: 1, Tail: 1}},
		{"head and offset", history.ReadQuery{SessionID: "s", Head: 1, Offset: 1}},
		{"tail and around line", history.ReadQuery{SessionID: "s", Tail: 1, AroundLine: 3}},
		{"around line and offset", history.ReadQuery{SessionID: "s", AroundLine: 3, Offset: 1}},
		{"context without around line", history.ReadQuery{SessionID: "s", Context: 2}},
		{"negative limit", history.ReadQuery{SessionID: "s", Limit: -1}},
		{"negative offset", history.ReadQuery{SessionID: "s", Offset: -1}},
		{"no refresh with tools", history.ReadQuery{SessionID: "s", NoRefresh: true, IncludeTools: true}},
		{"no refresh with tool role", history.ReadQuery{SessionID: "s", NoRefresh: true, Role: history.RoleTool}},
	} {
		if _, err := catalog.Read(t.Context(), tt.query); !errors.Is(err, history.ErrInvalidQuery) {
			t.Errorf("%s: error = %v, want ErrInvalidQuery", tt.name, err)
		}
	}
}
