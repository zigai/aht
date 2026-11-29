package agy_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

func writeConversation(t *testing.T, root string) {
	t.Helper()

	path := filepath.Join(
		root,
		"brain",
		"native-session",
		".system_generated",
		"logs",
		"transcript.jsonl",
	)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	body := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE",` +
		`"created_at":"2026-09-01T10:00:00Z",` +
		`"content":"<USER_REQUEST>\nRotate the refresh token\n</USER_REQUEST>"}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func execSummaries(t *testing.T, root string, statements string) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(t.Context(), statements); err != nil {
		t.Fatal(err)
	}
}

func searchConversation(t *testing.T, catalog history.Catalog) history.Conversation {
	t.Helper()

	result, err := catalog.Search(
		t.Context(),
		history.Query{Terms: []string{"refresh token"}},
	)
	if err != nil || len(result.Issues) != 0 || len(result.Matches) != 1 {
		t.Fatalf("search = %#v, %v", result, err)
	}

	return result.Matches[0].Conversation
}

func newCatalog(t *testing.T, root string) history.Catalog {
	t.Helper()

	return history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("agy"), Path: root}},
	}
}

func TestHistoryIndexesConversationSummaryTitles(t *testing.T) {
	// The default application directory under HOME stays empty, so titles can
	// only come from the indexed source rather than display-time lookups.
	t.Setenv("HOME", t.TempDir())

	root := t.TempDir()
	writeConversation(t, root)
	execSummaries(
		t,
		root,
		`CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '', workspace_uris TEXT NOT NULL);
		INSERT INTO conversation_summaries VALUES ('native-session', ' Token refresh ',
			'["file:///work/example"]');`,
	)

	catalog := newCatalog(t, root)

	c := searchConversation(t, catalog)
	if c.Title != "Token refresh" || c.CWD != "/work/example" || c.ProjectRoot != "/work/example" {
		t.Fatalf("conversation = %#v", c)
	}

	execSummaries(
		t,
		root,
		`UPDATE conversation_summaries SET title = 'Renamed token work'
			WHERE conversation_id = 'native-session'`,
	)

	if c := searchConversation(t, catalog); c.Title != "Renamed token work" ||
		c.CWD != "/work/example" {
		t.Fatalf("retitled conversation = %#v", c)
	}
}

func TestHistoryReadsConversationSummariesWithoutTitles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	root := t.TempDir()
	writeConversation(t, root)
	execSummaries(
		t,
		root,
		`CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,
			workspace_uris TEXT NOT NULL);
		INSERT INTO conversation_summaries VALUES ('native-session', '["file:///work/example"]');`,
	)

	c := searchConversation(t, newCatalog(t, root))
	if c.Title != "" || c.CWD != "/work/example" || c.SessionID != "native-session" {
		t.Fatalf("conversation = %#v", c)
	}
}

func TestHistoryReadsConversationSummaryParents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	root := t.TempDir()
	writeConversation(t, root)
	execSummaries(
		t,
		root,
		`CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '', workspace_uris TEXT NOT NULL,
			parent_conversation_id TEXT NOT NULL DEFAULT '');
		INSERT INTO conversation_summaries VALUES ('native-session', '', '[]', 'parent-session');`,
	)

	catalog := newCatalog(t, root)
	if c := searchConversation(t, catalog); c.ParentSessionID != "parent-session" {
		t.Fatalf("conversation = %#v", c)
	}

	result, err := catalog.Search(t.Context(), history.Query{
		ExcludeSubagents: true,
		Terms:            []string{"refresh token"},
	})
	if err != nil || len(result.Issues) != 0 || len(result.Matches) != 0 {
		t.Fatalf("subagent-free search = %#v, %v", result, err)
	}

	execSummaries(
		t,
		root,
		`UPDATE conversation_summaries SET parent_conversation_id = ''
			WHERE conversation_id = 'native-session'`,
	)

	if c := searchConversation(t, catalog); c.ParentSessionID != "" {
		t.Fatalf("detached conversation = %#v", c)
	}
}

func TestHistorySeparatesToolCallsFromToolOutput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	root := t.TempDir()

	path := filepath.Join(
		root,
		"brain",
		"native-session",
		".system_generated",
		"logs",
		"transcript.jsonl",
	)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	body := `{"step_index":0,"type":"USER_INPUT","content":"<USER_REQUEST>\nfind it\n</USER_REQUEST>"}
{"step_index":1,"type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command",` +
		`"args":{"CommandLine":"\"grep call-marker\""}}]}
{"step_index":2,"type":"RUN_COMMAND","content":"output-marker"}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	catalog := newCatalog(t, root)

	for _, tt := range []struct {
		term  string
		role  history.Role
		match bool
	}{
		{"call-marker", history.RoleToolCall, true},
		{"call-marker", history.RoleToolOutput, false},
		{"output-marker", history.RoleToolOutput, true},
		{"output-marker", history.RoleToolCall, false},
	} {
		result, err := catalog.Search(
			t.Context(),
			history.Query{Terms: []string{tt.term}, Role: tt.role},
		)
		if err != nil || len(result.Issues) != 0 || (len(result.Matches) == 1) != tt.match {
			t.Fatalf("search %q as %s = %#v, %v", tt.term, tt.role, result, err)
		}
	}
}
