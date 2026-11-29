package cursor_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	sessionID  = "0b7c5d1e-3f42-4a8e-9c61-2d5e8f7a9b10"
	childID    = "6a1f0e2d-8b3c-4d5e-a6f7-1c2b3d4e5f60"
	projectDir = "work-example-app"
	workspace  = "/work/example-app"
)

const conversationBody = `{"role":"user","message":{"content":[{"type":"text","text":` +
	`"<attached_files>\nnotes.md holds context-marker\n</attached_files>\n` +
	`<user_query>\nRotate the refresh token\n</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"Reading the handler first.\n\n[REDACTED]"},` +
	`{"type":"tool_use","name":"Grep","input":{"pattern":"call-marker"}}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"[REDACTED]"},` +
	`{"type":"tool_use","name":"Read","input":{"path":"/work/example-app/auth.go"}}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"The refresh token now rotates."}]}}
{"type":"turn_ended","status":"success"}
`

func writeFile(t *testing.T, path string, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func transcriptPath(root string, project string, id string) string {
	return filepath.Join(root, "projects", project, "agent-transcripts", id, id+".jsonl")
}

func trustWorkspace(t *testing.T, root string, path string) {
	t.Helper()

	writeFile(
		t,
		filepath.Join(root, "projects", projectDir, ".workspace-trusted"),
		`{"trustedAt":"2026-09-01T10:00:00.000Z","workspacePath":"`+path+`"}`,
	)
}

func writeChatMeta(t *testing.T, root string, id string, body string) {
	t.Helper()

	writeFile(
		t,
		filepath.Join(root, "chats", "5d41402abc4b2a76b9719d911017c592", id, "meta.json"),
		body,
	)
}

func newCatalog(t *testing.T, root string) history.Catalog {
	t.Helper()
	// The default Cursor home stays empty, so every result comes from root.
	t.Setenv("HOME", t.TempDir())

	return history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("cursor"), Path: root}},
	}
}

func search(t *testing.T, catalog history.Catalog, query history.Query) history.Result {
	t.Helper()

	result, err := catalog.Search(t.Context(), query)
	if err != nil || len(result.Issues) != 0 {
		t.Fatalf("search %#v = %#v, %v", query, result, err)
	}

	return result
}

func searchOne(t *testing.T, catalog history.Catalog, term string) history.Conversation {
	t.Helper()

	result := search(t, catalog, history.Query{Terms: []string{term}})
	if len(result.Matches) != 1 {
		t.Fatalf("search %q = %#v", term, result)
	}

	return result.Matches[0].Conversation
}

func TestHistoryReadsTrustedWorkspaceAndChatMetadata(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, projectDir, sessionID), conversationBody)
	trustWorkspace(t, root, workspace)
	writeChatMeta(t, root, sessionID, `{"schemaVersion":1,"createdAtMs":1788256800000,`+
		`"hasConversation":true,"title":" Token rotation ","updatedAtMs":1788256860000}`)

	catalog := newCatalog(t, root)

	c := searchOne(t, catalog, "refresh token")
	if c.SessionID != sessionID || c.CWD != workspace || c.ProjectRoot != workspace ||
		c.Title != "Token rotation" || c.ParentSessionID != "" ||
		!c.CreatedAt.Equal(time.UnixMilli(1788256800000)) ||
		!c.UpdatedAt.Equal(time.UnixMilli(1788256860000)) {
		t.Fatalf("conversation = %#v", c)
	}

	writeChatMeta(t, root, sessionID, `{"schemaVersion":1,"createdAtMs":1788256800000,`+
		`"hasConversation":true,"title":"Renamed rotation","updatedAtMs":1788256920000}`)

	if c := searchOne(t, catalog, "refresh token"); c.Title != "Renamed rotation" ||
		!c.UpdatedAt.Equal(time.UnixMilli(1788256920000)) {
		t.Fatalf("retitled conversation = %#v", c)
	}
}

func TestHistoryLeavesUnrecordedWorkspacesEmpty(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, "empty-window", sessionID), conversationBody)
	writeFile(t, transcriptPath(root, projectDir, childID), conversationBody)
	// A trust file naming another workspace than its project directory is ignored.
	trustWorkspace(t, root, "/work/other-app")
	writeChatMeta(t, root, sessionID, `{"schemaVersion":1,"createdAtMs":1788256800000,`+
		`"hasConversation":true,"title":"No update time"}`)
	writeChatMeta(t, root, childID, `{"schemaVersion":1,"title":"torn`)

	result := search(t, newCatalog(t, root), history.Query{Terms: []string{"refresh token"}})
	if len(result.Matches) != 2 {
		t.Fatalf("search = %#v", result)
	}

	for _, match := range result.Matches {
		c := match.Conversation
		if c.CWD != "" || c.ProjectRoot != "" || !c.CreatedAt.IsZero() || c.UpdatedAt.IsZero() {
			t.Fatalf("conversation = %#v", c)
		}

		if title := map[string]string{sessionID: "No update time", childID: ""}[c.SessionID]; c.Title != title {
			t.Fatalf("conversation %s title = %q, want %q", c.SessionID, c.Title, title)
		}
	}
}

func TestHistorySplitsUserQueriesFromInjectedContext(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, projectDir, sessionID), conversationBody)

	catalog := newCatalog(t, root)

	for _, tt := range []struct {
		term  string
		role  history.Role
		match bool
	}{
		{"Rotate the refresh", history.RoleUser, true},
		{"context-marker", history.RoleUser, false},
		{"context-marker", history.RoleContext, true},
		{"attached_files", history.RoleContext, true},
		{"user_query", history.RoleAll, false},
		{"REDACTED", history.RoleAll, false},
		{"Reading the handler", history.RoleAssistant, true},
		{"call-marker", history.RoleToolCall, true},
		{"call-marker", history.RoleAssistant, false},
		{"call-marker", history.RoleToolOutput, false},
	} {
		result := search(t, catalog, history.Query{Terms: []string{tt.term}, Role: tt.role})
		if (len(result.Matches) == 1) != tt.match {
			t.Fatalf("search %q as %s = %#v", tt.term, tt.role, result)
		}
	}

	c := searchOne(t, catalog, "refresh token")
	if c.Prompt != "Rotate the refresh token" || c.Messages != 3 {
		t.Fatalf("conversation = %#v", c)
	}
}

func TestHistoryReadsConversationMessages(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, projectDir, sessionID), conversationBody)

	catalog := newCatalog(t, root)

	type message struct {
		role history.Role
		text string
		line int
	}

	want := []message{
		{
			history.RoleContext,
			"<attached_files>\nnotes.md holds context-marker\n</attached_files>",
			1,
		},
		{history.RoleUser, "Rotate the refresh token", 1},
		{history.RoleAssistant, "Reading the handler first.", 2},
		{history.RoleToolCall, `Grep {"pattern":"call-marker"}`, 2},
		{history.RoleToolCall, `Read {"path":"/work/example-app/auth.go"}`, 3},
		{history.RoleAssistant, "The refresh token now rotates.", 4},
	}

	for _, includeTools := range []bool{false, true} {
		result, err := catalog.Read(t.Context(), history.ReadQuery{
			SessionID:    sessionID[:8],
			Role:         history.RoleAll,
			IncludeTools: includeTools,
		})
		if err != nil {
			t.Fatal(err)
		}

		got := make([]message, 0, len(result.Messages))
		for _, m := range result.Messages {
			got = append(got, message{m.Role, m.Text, m.Line})
		}

		expected := slices.DeleteFunc(slices.Clone(want), func(m message) bool {
			return !includeTools && m.role == history.RoleToolCall
		})
		if result.Conversation.SessionID != sessionID || !slices.Equal(got, expected) {
			t.Fatalf("read with tools %v = %#v, want %#v", includeTools, got, expected)
		}
	}
}

func TestHistoryReadsSubagentsAsChildConversations(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, projectDir, sessionID), conversationBody)
	trustWorkspace(t, root, workspace)

	child := filepath.Join(
		root,
		"projects",
		projectDir,
		"agent-transcripts",
		sessionID,
		"subagents",
		childID+".jsonl",
	)
	writeFile(
		t,
		child,
		`{"role":"user","message":{"content":[{"type":"text","text":"Audit subagent-marker"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"Audited."}]}}
`,
	)

	catalog := newCatalog(t, root)

	c := searchOne(t, catalog, "subagent-marker")
	if c.SessionID != childID || c.ParentSessionID != sessionID || c.CWD != workspace {
		t.Fatalf("subagent = %#v", c)
	}

	if c := searchOne(
		t,
		catalog,
		"refresh token",
	); c.SessionID != sessionID ||
		c.ParentSessionID != "" {
		t.Fatalf("parent = %#v", c)
	}

	var filter history.Filter

	filter.ExcludeSubagents = true

	result := search(t, catalog, history.Query{Filter: filter, Terms: []string{"subagent-marker"}})
	if len(result.Matches) != 0 {
		t.Fatalf("subagent-free search = %#v", result)
	}
}

func TestHistoryReadsLegacyFlatTranscripts(t *testing.T) {
	root := t.TempDir()
	writeFile(
		t,
		filepath.Join(root, "projects", projectDir, "agent-transcripts", sessionID+".jsonl"),
		conversationBody,
	)
	trustWorkspace(t, root, workspace)

	if c := searchOne(
		t,
		newCatalog(t, root),
		"refresh token",
	); c.SessionID != sessionID ||
		c.CWD != workspace {
		t.Fatalf("conversation = %#v", c)
	}
}

func TestHistorySkipsFilesOutsideAgentTranscripts(t *testing.T) {
	root := t.TempDir()
	writeFile(t, transcriptPath(root, projectDir, sessionID), conversationBody)

	foreign := `{"refresh token":"not a transcript"}` + "\n"
	for _, path := range []string{
		filepath.Join(root, "extensions", "example.ext", "refresh.jsonl"),
		filepath.Join(root, "mcps", "server", "refresh.jsonl"),
		filepath.Join(root, "canvases", "refresh.jsonl"),
		filepath.Join(root, "ai-tracking", "refresh.jsonl"),
		filepath.Join(root, "chats", "5d41402abc4b2a76b9719d911017c592", sessionID, "refresh.jsonl"),
		filepath.Join(root, "projects", projectDir, "mcps", "server", "refresh.jsonl"),
		filepath.Join(root, "projects", projectDir, "canvases", "refresh.jsonl"),
		filepath.Join(root, "projects", projectDir, "terminals", "refresh.jsonl"),
		filepath.Join(root, "projects", projectDir, "refresh.jsonl"),
		filepath.Join(root, "projects", projectDir, "agent-transcripts", sessionID, "refresh.jsonl"),
		filepath.Join(
			root, "projects", projectDir, "agent-transcripts", sessionID, "subagents", "deeper", "refresh.jsonl",
		),
	} {
		writeFile(t, path, foreign)
	}

	result := search(t, newCatalog(t, root), history.Query{Terms: []string{"refresh token"}})
	if len(result.Matches) != 1 || result.Matches[0].Conversation.SessionID != sessionID ||
		len(result.Sources) != 1 || result.Sources[0].Files != 1 {
		t.Fatalf("search = %#v", result)
	}
}
