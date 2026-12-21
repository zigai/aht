package history_test

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	//go:embed testdata/tree.jsonl
	treeHistory string

	//go:embed testdata/tool.jsonl
	toolHistory string

	//go:embed testdata/agy-transcript.jsonl
	agyTranscript string

	//go:embed testdata/claude.jsonl
	claudeHistory string

	//go:embed testdata/codex.jsonl
	codexHistory string

	//go:embed testdata/codex-rollout.jsonl
	codexRolloutHistory string

	//go:embed testdata/copilot-tool-requests.jsonl
	copilotToolRequestHistory string

	//go:embed testdata/environment-context.jsonl
	environmentContextHistory string

	//go:embed testdata/kimi-wire.jsonl
	kimiWireHistory string

	//go:embed testdata/kimi-wire-mirrored-tail.jsonl
	kimiMirroredWireTail string

	//go:embed testdata/qwen.jsonl
	qwenHistory string

	//go:embed testdata/qwen-other-session.jsonl
	qwenOtherSessionHistory string

	//go:embed testdata/qwen-system-only.jsonl
	qwenSystemOnlyHistory string

	//go:embed testdata/recently-created.jsonl
	recentlyCreatedHistory string

	//go:embed testdata/recently-updated.jsonl
	recentlyUpdatedHistory string

	//go:embed testdata/report.jsonl
	reportHistory string
)

// toolHistory has a tool message newer than its searchable text, so searching
// with tools can only change excerpts, never conversation metadata.
//

func writeHistory(t *testing.T, root string, name string, body string) string {
	t.Helper()

	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func searchFile(
	t *testing.T,
	h registry.Harness,
	name string, body string, text string,
	tools bool,
) history.Result {
	t.Helper()
	path := writeHistory(t, t.TempDir(), name, body)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: h, Path: path}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{text}, IncludeTools: tools})
	if err != nil {
		t.Fatalf("search failed: %v, %#v", err, result.Issues)
	}

	return result
}

func TestNativeJSONLReaders(t *testing.T) {
	t.Parallel()

	claudeTranscript := claudeHistory

	codexTranscript := codexHistory

	qwenTranscript := qwenHistory

	tests := []struct {
		name    string
		harness registry.Harness
		file    string
		body    string
	}{
		{"pi", registry.Harness("pi"), "session.jsonl", treeHistory},
		{"prime-agent", registry.Harness("prime-agent"), "session.jsonl", treeHistory},
		{
			"omp",
			registry.Harness("omp"),
			"session.jsonl",
			strings.ReplaceAll(
				treeHistory,
				`{"type":"session_info","name":"Authentication work"}`,
				`{"type":"title_change","title":"Authentication work"}`,
			),
		},
		{"openclaw", registry.Harness("openclaw"), "session.jsonl", treeHistory},
		{
			"claude",
			registry.Harness("claude"),
			"session.jsonl",
			claudeTranscript,
		},
		{
			"codex",
			registry.Harness("codex"),
			"rollout-session.jsonl",
			codexTranscript,
		},
		{
			"copilot",
			registry.Harness("copilot"),
			"events.jsonl",
			`{"type":"session.start","data":{"sessionId":"native-session","context":{"cwd":"/work/project"}}}
{"type":"user.message","id":"u1","data":{"content":"Refresh Token"}}
{"type":"assistant.message_delta","data":{"deltaContent":"Refresh Token"}}
{"type":"tool.execution_complete","data":{"result":{"content":"tool-only"}}}
{"type":"assistant.reasoning","data":{"content":"reasoning-only"}}
`,
		},
		{
			"kimi",
			registry.Harness("kimi-code"),
			"native-session/agents/main/wire.jsonl",
			kimiWireHistory,
		},
		{
			"agy",
			registry.Harness("agy"),
			"brain/native-session/.system_generated/logs/transcript.jsonl",
			agyTranscript,
		},
		{
			"cline",
			registry.Harness("cline"),
			"native-session.messages.json",
			`{"version":1,"sessionId":"native-session",` +
				`"system_prompt":"system-only","messages":[{"id":"u1",` +
				`"role":"user","content":"Refresh Token"},{"role":"tool",` +
				`"content":[{"type":"tool-result",` +
				`"output":{"value":"tool-only"}}]},{"role":"assistant",` +
				`"content":[{"type":"reasoning","text":"reasoning-only"}]}]}`,
		},
		{
			"qwen",
			registry.Harness("qwen"),
			"native-session.jsonl",
			qwenTranscript,
		},
		{
			"amp",
			registry.Harness("amp"),
			"T-native-session.json",
			`{"v":1,"id":"native-session","title":"Authentication work",` +
				`"env":{"initial":{"trees":[{"uri":"file:///work/` +
				`project"}]}},"messages":[{"messageId":0,"role":"user",` +
				`"content":[{"type":"text","text":"Refresh Token"}]},` +
				`{"messageId":1,"role":"tool","content":[{"type":"tool-result` +
				`","output":"tool-only"}]},{"messageId":2,"role":"assistant",` +
				`"content":[{"type":"thinking","thinking":"reasoning-only"}]}` +
				`,{"messageId":3,"role":"system","content":"system-only"}]}`,
		},
		{
			"jcode",
			registry.Harness("jcode"),
			"native-session.json",
			`{"id":"native-session","title":"Authentication work",` +
				`"working_dir":"/work/project","messages":[` +
				`{"id":"u1","role":"user","content":[{"type":"text","text":"Refresh Token"}]},` +
				`{"id":"s1","role":"user","display_role":"system","content":[{"type":"text","text":"system-only"}]},` +
				`{"id":"t1","role":"user","content":[{"type":"tool_result","content":"tool-only"}]},` +
				`{"id":"a1","role":"assistant","content":[{"type":"thinking","text":"reasoning-only"}]}]}`,
		},
		{
			"fx",
			registry.Harness("fx"),
			"native-session/log.jsonl",
			`{"v":1,"seq":1,"ts":1765360800000,"kind":"session_created",` +
				`"id":"native-session","workspace":"/work/project"}` + "\n" +
				`{"v":1,"seq":2,"ts":1765360801000,"kind":"item","turn":1,"type":"user",` +
				`"data":{"text":"Refresh Token"}}` + "\n" +
				`{"v":1,"seq":3,"ts":1765360802000,"kind":"item","turn":1,"type":"tool_result",` +
				`"data":{"call_id":"c1","tool_name":"shell","status":"success",` +
				`"preview":"tool-only"}}` + "\n" +
				`{"v":1,"seq":4,"ts":1765360803000,"kind":"item","turn":1,"type":"context_note",` +
				`"data":{"text":"system-only"}}` + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertNativeTextPolicy(t, tt.harness, tt.file, tt.body)
		})
	}
}

func TestRegistryJoinPreservesIdentityPathsAndIncarnations(t *testing.T) {
	t.Parallel()
	catalog, path := indexedFixture(t)

	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(filepath.Dir(path), linked); err != nil {
		t.Fatal(err)
	}

	loop := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	updated := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sessions := []registry.Session{
		{
			ID:          "path-only",
			Harness:     registry.Harness("pi"),
			SessionPath: filepath.Join(linked, filepath.Base(path)),
			UpdatedAt:   updated,
			Liveness: registry.NewLiveness(
				registry.PresenceGone,
				registry.ActivityValue(nil),
				nil, time.Time{}, "",
			),
		},
		{ID: "wrong-id", Harness: registry.Harness("pi"), SessionID: "other", SessionPath: path},
		{
			ID:          "first",
			Harness:     registry.Harness("pi"),
			SessionID:   "native-session",
			SessionPath: path,
			UpdatedAt:   updated,
			Liveness: registry.NewLiveness(
				registry.PresenceGone,
				registry.ActivityValue(nil),
				nil, time.Time{}, "",
			),
		},
		{
			ID:          "wrong-path",
			Harness:     registry.Harness("pi"),
			SessionID:   "native-session",
			SessionPath: loop,
		},
		{
			ID:          "second",
			Harness:     registry.Harness("pi"),
			SessionID:   "native-session",
			SessionPath: filepath.Join(linked, filepath.Base(path)),
			UpdatedAt:   updated,
			Liveness: registry.NewLiveness(
				registry.PresenceLive,
				registry.ActivityValue(nil),
				nil, time.Time{}, "",
			),
		},
		{
			ID:        "id-only",
			Harness:   registry.Harness("pi"),
			SessionID: "native-session",
			UpdatedAt: updated,
		},
		{
			ID:          "wrong-harness",
			Harness:     registry.Harness("codex"),
			SessionID:   "native-session",
			SessionPath: path,
		},
	}
	query := history.Query{Terms: []string{"refresh"}, Registry: sessions}
	result := requireIndexedMatches(t, catalog, query, 1)

	want := []history.RegistryState{
		{RegistryID: "path-only", Presence: registry.PresenceGone, UpdatedAt: updated},
		{RegistryID: "first", Presence: registry.PresenceGone, UpdatedAt: updated},
		{RegistryID: "second", Presence: registry.PresenceLive, UpdatedAt: updated},
		{RegistryID: "id-only", Presence: registry.PresenceUnknown, UpdatedAt: updated},
	}
	if diff := cmp.Diff(want, result.Matches[0].RegistryStates); diff != "" {
		t.Fatalf("registry states (-want +got):\n%s", diff)
	}

	query.Presence = registry.PresenceLive
	requireIndexedMatches(t, catalog, query, 1)
	query.Presence = registry.PresenceGone
	requireIndexedMatches(t, catalog, query, 0)
	query.Presence = ""
	query.Dirs = []string{"/unrelated"}
	requireIndexedMatches(t, catalog, query, 0)
}

func TestSearchFiltersMetadataAndRegistryJoin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := writeHistory(t, root, "session.jsonl", treeHistory)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
	}
	q := history.Query{
		Terms: []string{"refresh token"},
		Dirs:  []string{"/work/project"},
		Registry: []registry.Session{
			{
				ID:          "live",
				Harness:     registry.Harness("pi"),
				SessionID:   "native-session",
				SessionPath: path,
				UpdatedAt:   time.Now(),
				Liveness: registry.NewLiveness(
					registry.PresenceLive,
					registry.ActivityValue(nil),
					nil, time.Time{}, "",
				),
			},
			{
				ID:        "wrong-harness",
				Harness:   registry.Harness("codex"),
				SessionID: "native-session",
				Liveness: registry.NewLiveness(
					registry.PresenceLive,
					registry.ActivityValue(nil),
					nil, time.Time{}, "",
				),
			},
			{
				ID:          "wrong-profile",
				Harness:     registry.Harness("pi"),
				SessionID:   "native-session",
				SessionPath: "/other/session.jsonl",
				Liveness: registry.NewLiveness(
					registry.PresenceLive,
					registry.ActivityValue(nil),
					nil, time.Time{}, "",
				),
			},
		},
	}

	result, err := c.Search(t.Context(), q)
	if err != nil || len(result.Matches) != 1 {
		t.Fatalf("search = %#v, %v", result, err)
	}

	m := result.Matches[0]
	if m.Conversation.Title != "Authentication work" || m.Conversation.CreatedAt.IsZero() ||
		len(m.RegistryStates) != 1 ||
		m.RegistryStates[0].RegistryID != "live" {
		t.Fatalf("metadata = %#v", m)
	}

	q.Dirs = []string{"/work/proj"}

	result, err = c.Search(t.Context(), q)
	if err != nil || len(result.Matches) != 0 {
		t.Fatal("directory filter matched a non-directory prefix")
	}

	q.Dirs = nil
	q.CaseSensitive = true
	q.Terms = []string{"REFRESH TOKEN"}

	result, err = c.Search(t.Context(), q)
	if err != nil || len(result.Matches) != 0 {
		t.Fatal("case-sensitive search ignored case")
	}
}

func TestPartialSearchAndLimits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "a.jsonl", treeHistory+"invalid private-content\n")
	writeHistory(
		t,
		root,
		"b.jsonl",
		strings.ReplaceAll(treeHistory, "native-session", "other-session"),
	)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}, Limit: 1})
	if err != nil || len(result.Matches) != 1 || !result.Truncated || len(result.Issues) != 1 ||
		!result.Issues[0].IsRecord {
		t.Fatalf("partial = %#v, %v", result, err)
	}

	if strings.Contains(result.Issues[0].Message, "private-content") {
		t.Fatal("malformed transcript echoed in diagnostic")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := c.Search(
		ctx,
		history.Query{Terms: []string{"x"}},
	); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf("cancellation = %v", err)
	}

	for _, q := range []history.Query{
		{},
		{
			Terms: []string{
				"x",
			},
			Limit: -1,
		},
		{
			Terms: []string{
				"(",
			},
			Regex: true,
		},
		{
			Terms: []string{
				"x",
			},
			Sort: "score",
		},
		{
			Terms: []string{
				"x",
			},
			Presence: registry.PresenceUnknown,
		},
		{Terms: []string{"x", "y"}, Any: true, SameMessage: true},
		{Terms: []string{"x"}, ExcerptRunes: -1},
		{Terms: []string{"x"}, ExcludeHarnesses: []registry.Harness{"bad"}},
		{Terms: []string{"x"}, NoRefresh: true, IncludeTools: true},
		{Terms: []string{"x"}, NoRefresh: true, Role: history.RoleTool},
		{Terms: []string{"x"}, NoRefresh: true, Role: history.RoleToolOutput},
		{Terms: []string{"x"}, Role: "tool-calls"},
		{Terms: []string{"x", "y"}, Any: true, AnyGroups: [][]string{{"a", "b"}}},
		{AnyGroups: [][]string{{}}},
		{AnyGroups: [][]string{{"a", " "}}},
		{AnyGroups: [][]string{{"("}}, Regex: true},
		{Terms: []string{"x"}, ExcludeSubagents: true, GroupSubagents: true},
		{Terms: []string{"x"}, Files: []string{" "}},
		{Terms: []string{"x"}, Tools: []string{""}},
	} {
		if _, err := c.Search(t.Context(), q); !errors.Is(err, history.ErrInvalidQuery) {
			t.Fatalf("invalid query accepted: %#v", q)
		}
	}
}

func TestSearchOptionalLimit(t *testing.T) {
	const conversations = 1002

	root := t.TempDir()

	for i := range conversations {
		id := strconv.Itoa(i)
		writeHistory(t, root, id+".jsonl", strings.ReplaceAll(treeHistory, "native-session", id))
	}

	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
	}
	for _, limit := range []int{0, 50, 1001, conversations, 2000} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			result, err := c.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh"}, Limit: limit},
			)

			want := conversations
			if limit > 0 {
				want = min(want, limit)
			}

			if err != nil || len(result.Matches) != want ||
				result.Truncated != (want < conversations) {
				t.Fatalf(
					"limit %d: matches=%d truncated=%t err=%v",
					limit,
					len(result.Matches),
					result.Truncated,
					err,
				)
			}
		})
	}
}

func TestHistoryWalkSkipsDependencyDirectories(t *testing.T) {
	t.Parallel()

	for _, harness := range []registry.Harness{"pi", "omp", "claude"} {
		t.Run(string(harness), func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), ".cache")

			body := treeHistory
			if harness == "claude" {
				body = claudeHistory
			}

			visible := writeHistory(t, root, "sessions/session.jsonl", body)
			for _, name := range []string{
				".git", "node_modules", ".cache", ".npm", ".cargo", "vendor", "__pycache__", ".venv", "venv",
			} {
				writeHistory(t, root, filepath.Join("extensions", name, "dependency.jsonl"), body)
			}

			for _, mode := range searchModes(t, []history.Source{{Harness: harness, Path: root}}) {
				t.Run(mode.name, func(t *testing.T) {
					result, err := mode.catalog.Search(t.Context(), history.Query{Text: "refresh"})
					requireMatches(t, result, err, 1)

					if result.Matches[0].Conversation.Path != visible || len(result.Issues) != 0 {
						t.Fatalf("walk returned dependency content: %+v", result)
					}
				})
			}
		})
	}
}

func TestMissingUnsupportedAndSymlinkSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	outside := writeHistory(t, t.TempDir(), "session.jsonl", treeHistory)
	if err := os.Symlink(outside, filepath.Join(root, "outside.jsonl")); err != nil {
		t.Fatal(err)
	}

	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: root},
			{Harness: registry.Harness("codex"), Path: filepath.Join(root, "absent")},
			{Harness: registry.Harness("unregistered"), Path: root},
		},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	if !errors.Is(err, history.ErrIncomplete) || !errors.Is(err, history.ErrUnsupportedHarness) ||
		len(result.Matches) != 0 ||
		result.Sources[1].Status != "missing" ||
		result.Sources[2].Status != "unsupported" {
		t.Fatalf("coverage = %#v, %v", result, err)
	}
}

func TestUnicodeExcerptAndJSON(t *testing.T) {
	t.Parallel()

	body := strings.Replace(
		treeHistory,
		"Find the Refresh Token handler",
		strings.Repeat("é", 300)+" İSTANBUL refresh token "+strings.Repeat("é", 300),
		1,
	)

	result := searchFile(t, registry.Harness("pi"), "session.jsonl", body, "istanbul", false)
	if len(result.Matches) != 1 ||
		!strings.Contains(result.Matches[0].Excerpts[0].Text, "İSTANBUL") {
		t.Fatalf("Unicode match = %#v", result)
	}

	encoded, err := json.Marshal(result)
	if err != nil || !json.Valid(encoded) {
		t.Fatalf("invalid JSON: %v", err)
	}
}

func TestKimiNativeDirectoryMetadata(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	session := "sessions/wd_project_0123456789ab/native-session/"
	writeHistory(
		t,
		root,
		session+"state.json",
		`{"id":"native-session","version":2,"title":"Authentication `+
			`work","titleKind":"custom","lastPrompt":"Saved prompt",`+
			`"cwd":"/work/example-project","createdAt":1788220800000,`+
			`"updatedAt":1788220803000}`,
	)
	path := writeHistory(t, root, session+"agents/main/wire.jsonl", kimiWireHistory)
	writeHistory(
		t,
		root,
		session+"agents/agent-0/wire.jsonl",
		strings.ReplaceAll(kimiWireHistory, "Refresh Token", "child-only"),
	)
	writeHistory(
		t,
		root,
		"sessions/legacy/context.jsonl",
		`{"role":"user","content":"refresh token"}`,
	)

	link := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		path string
	}{
		{"directory", filepath.Join(root, "sessions")}, {"file", path}, {"symlink", link},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			catalog := history.Catalog{
				IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
				Sources: []history.Source{
					{Harness: registry.Harness("kimi-code"), Path: test.path},
				},
			}

			result, err := catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh"}, Dirs: []string{"/work/example-project"}},
			)
			if err != nil || len(result.Matches) != 1 {
				t.Fatalf("native history = %#v, %v", result, err)
			}

			assertKimiNativeMetadata(t, result.Matches[0].Conversation)

			result, err = catalog.Search(
				t.Context(),
				history.Query{
					Terms:       []string{"refresh"},
					IgnorePaths: []string{"/work/example-project"},
				},
			)
			if err != nil || len(result.Matches) != 0 {
				t.Fatalf("ignored cwd = %#v, %v", result, err)
			}

			result, err = catalog.Search(t.Context(), history.Query{Terms: []string{"child-only"}})
			if err != nil || len(result.Matches) != 0 {
				t.Fatalf("subagent collected independently = %#v, %v", result, err)
			}
		})
	}
}

func assertKimiNativeMetadata(t *testing.T, conversation history.Conversation) {
	t.Helper()

	if conversation.SessionID != "native-session" || conversation.CWD != "/work/example-project" ||
		conversation.Title != "Authentication work" ||
		conversation.CustomTitle != "Authentication work" ||
		conversation.Messages != 2 ||
		!conversation.CreatedAt.Equal(time.UnixMilli(1788220800000)) ||
		!conversation.UpdatedAt.Equal(time.UnixMilli(1788220803000)) {
		t.Fatalf("native metadata = %#v", conversation)
	}
}

func TestAntigravityApplicationDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	root := filepath.Join(home, ".gemini", "antigravity-cli")
	logs := "brain/native-session/.system_generated/logs/"
	writeHistory(t, root, logs+"transcript_full.jsonl", agyTranscript+`{"step_index":`+"\n"+
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE",`+
		`"created_at":"2026-09-01T10:00:12Z","content":"after-malformed-record full-only-detail"}`+"\n")
	writeHistory(
		t,
		root,
		logs+"transcript.jsonl",
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE",`+
			`"created_at":"2026-09-01T10:00:00Z",`+
			`"content":"<USER_REQUEST>\nRefresh Token compact-only-ignored\n</USER_REQUEST>"}`+"\n",
	)
	writeHistory(t, root, logs+"chunks/transcript/00000000.jsonl", agyTranscript)
	writeHistory(t, root, "brain/native-session/scratch/transcript.jsonl", agyTranscript)
	writeHistory(
		t,
		root,
		"brain/second-session/.system_generated/logs/transcript.jsonl",
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE",`+
			`"created_at":"2026-09-02T10:00:00Z",`+
			`"content":"<USER_REQUEST>\nRotate the refresh token <truncated 64 bytes>"}`+"\n",
	)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("agy"), Path: root}},
	}
	search := func(query history.Query) history.Result {
		t.Helper()

		result, err := catalog.Search(t.Context(), query)
		if err != nil {
			t.Fatalf("search %#v: %v, %#v", query, err, result.Issues)
		}

		return result
	}

	result := search(history.Query{Terms: []string{"refresh token"}})
	if len(result.Matches) != 2 || len(result.Issues) != 1 || !result.Issues[0].IsRecord {
		t.Fatalf("without metadata = %#v", result)
	}

	assertAntigravityConversations(t, result.Matches, "")

	writeAntigravityMetadata(t, root)

	result = search(history.Query{
		Terms: []string{"refresh token"},
		Dirs:  []string{"/work/example project"},
	})
	if len(result.Matches) != 1 {
		t.Fatalf("workspace search = %#v", result.Matches)
	}

	assertAntigravityConversations(t, result.Matches, "/work/example project")

	result = search(history.Query{
		Terms: []string{"refresh token"},
		Dirs:  []string{"/work/second"},
	})
	if len(result.Matches) != 1 || result.Matches[0].Conversation.SessionID != "second-session" {
		t.Fatalf("prompt history workspace = %#v", result.Matches)
	}

	for _, test := range []struct {
		query history.Query
		want  int
	}{
		{history.Query{Terms: []string{"full-only-detail"}}, 1},
		{history.Query{Terms: []string{"compact-only-ignored"}}, 0},
		{history.Query{Terms: []string{"current local time"}}, 0},
		{history.Query{Terms: []string{"current local time"}, Role: history.RoleContext}, 1},
		{history.Query{Terms: []string{"refresh-call"}}, 0},
		{history.Query{Terms: []string{"refresh-call"}, IncludeTools: true}, 1},
	} {
		if got := search(test.query); len(got.Matches) != test.want {
			t.Fatalf("%#v = %d matches, want %d", test.query, len(got.Matches), test.want)
		}
	}
}

func writeAntigravityMetadata(t *testing.T, root string) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(
		t.Context(),
		`PRAGMA journal_mode=WAL;
		CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '', workspace_uris TEXT NOT NULL);
		INSERT INTO conversation_summaries VALUES ('native-session', 'Token refresh',
			'["vscode-remote://host/elsewhere","file:///work/example%20project"]');`,
	); err != nil {
		t.Fatal(err)
	}

	writeHistory(t, root, "history.jsonl", `{"display":"x","conversationId":"native-session",`+
		`"workspace":"/work/stale"}`+"\n{not json\n"+
		`{"display":"y","conversationId":"second-session","workspace":"/work/second"}`+"\n")
}

func assertAntigravityConversations(t *testing.T, matches []history.Match, workspace string) {
	t.Helper()

	for _, match := range matches {
		c := match.Conversation
		if want := []string{"agy", "--conversation", c.SessionID}; !slices.Equal(
			match.ResumeCommand,
			want,
		) {
			t.Fatalf("resume command = %q, want %q", match.ResumeCommand, want)
		}

		if c.SessionID == "second-session" {
			if filepath.Base(c.Path) != "transcript.jsonl" ||
				c.Prompt != "Rotate the refresh token <truncated 64 bytes>" || c.Messages != 1 {
				t.Fatalf("truncated request = %#v", c)
			}

			continue
		}

		title := ""
		if workspace != "" {
			title = "Token refresh"
		}

		if c.SessionID != "native-session" || filepath.Base(c.Path) != "transcript_full.jsonl" ||
			c.Prompt != "Refresh Token" ||
			c.Title != title || c.CWD != workspace || c.ProjectRoot != workspace ||
			c.Model != "gemini-example" || c.Messages != 3 ||
			!c.CreatedAt.Equal(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)) ||
			!c.UpdatedAt.Equal(time.Date(2026, 9, 1, 10, 0, 12, 0, time.UTC)) {
			t.Fatalf("conversation = %#v", c)
		}
	}
}

var kimiMirroredWireHistory = kimiWireHistory + kimiMirroredWireTail

func TestKimiWireMirrorsDoNotDuplicateMessages(t *testing.T) {
	t.Parallel()

	result := searchFile(
		t,
		registry.Harness("kimi-code"),
		"native-session/agents/main/wire.jsonl",
		kimiMirroredWireHistory,
		"refresh token",
		false,
	)
	if len(result.Matches) != 1 || result.Matches[0].Conversation.Messages != 2 ||
		result.Matches[0].MatchingParts != 2 ||
		result.Matches[0].Conversation.Model != "example-model" {
		t.Fatalf("mirrored messages = %#v", result)
	}

	tools := searchFile(
		t,
		registry.Harness("kimi-code"),
		"native-session/agents/main/wire.jsonl",
		kimiMirroredWireHistory,
		"tool-only",
		true,
	)
	if len(tools.Matches) != 1 || tools.Matches[0].MatchingParts != 1 {
		t.Fatalf("mirrored tool results = %#v", tools)
	}

	injected := searchFile(
		t,
		registry.Harness("kimi-code"),
		"native-session/agents/main/wire.jsonl",
		kimiMirroredWireHistory,
		"injected-only",
		false,
	)
	if len(injected.Matches) != 0 {
		t.Fatalf("injected context was searched = %#v", injected)
	}
}

func assertNativeTextPolicy(t *testing.T, h registry.Harness, file string, body string) {
	t.Helper()

	result := searchFile(t, h, file, body, "refresh token", false)
	if len(result.Matches) != 1 || result.Matches[0].Conversation.SessionID != "native-session" {
		t.Fatalf("matches = %#v", result.Matches)
	}

	if (h == registry.Harness("omp") || h == registry.Harness("pi") || h == registry.Harness("qwen")) &&
		result.Matches[0].Conversation.Title != "Authentication work" {
		t.Fatalf(
			"%s conversation title = %q, want %q",
			h,
			result.Matches[0].Conversation.Title,
			"Authentication work",
		)
	}

	if result.Matches[0].RegistryStates == nil || len(result.Matches[0].RegistryStates) != 0 {
		t.Fatal("untracked historical session should have unknown presence")
	}

	if h == registry.Harness("codex") && result.Matches[0].MatchingParts != 1 {
		t.Fatal("duplicated mirrored Codex event")
	}

	assertRoleFilteringPolicy(t, h, file, body)
}

func splitToolRole(role history.Role) bool {
	return role == history.RoleToolCall || role == history.RoleToolOutput
}

func assertRoleFilteringPolicy(t *testing.T, h registry.Harness, file string, body string) {
	t.Helper()

	for _, text := range []string{"tool-only", "reasoning-only", "system-only"} {
		if got := searchFile(t, h, file, body, text, false); len(got.Matches) != 0 {
			t.Fatalf("default search exposed %s", text)
		}
	}

	if got := searchFile(
		t,
		h,
		file,
		body,
		"tool-only",
		true,
	); len(got.Matches) != 1 ||
		!splitToolRole(got.Matches[0].Excerpts[0].Role) {
		t.Fatalf("tool opt-in = %#v", got.Matches)
	}

	if got := searchFile(t, h, file, body, "reasoning-only", true); len(got.Matches) != 0 {
		t.Fatal("tool opt-in exposed reasoning")
	}
}

func TestQwenHistorySourcesAtDifferentDepths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	const (
		parent = `{"uuid":"u1","sessionId":"main","type":"user","cwd":"/work/` +
			`project","message":{"role":"user","parts":[{"text":"refresh ` +
			`parent"}]}}` + "\n"
		child = `{"uuid":"u2","sessionId":"main","type":"user","cwd":"/work/` +
			`project","message":{"role":"user","parts":[{"text":"refresh ` +
			`child"}]}}` + "\n"
	)

	writeHistory(t, root, "projects/-work-project/chats/main.jsonl", parent)
	writeHistory(
		t,
		root,
		"projects/-work-project/chats/archive/archived.jsonl",
		strings.ReplaceAll(parent, "main", "archived"),
	)
	writeHistory(t, root, "projects/-work-project/subagents/main/agent-a1.jsonl", child)
	writeHistory(
		t,
		root,
		"projects/-work-project/memory/ignored.jsonl",
		strings.ReplaceAll(parent, "main", "memory"),
	)
	writeHistory(
		t,
		root,
		"projects/-work-project/workflows/run/journal.jsonl",
		strings.ReplaceAll(parent, "main", "workflow"),
	)

	for _, test := range []struct {
		name string
		path string
	}{
		{"runtime", root},
		{"projects", filepath.Join(root, "projects")},
		{"project", filepath.Join(root, "projects", "-work-project")},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			catalog := history.Catalog{
				IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
				Sources:   []history.Source{{Harness: registry.Harness("qwen"), Path: test.path}},
			}

			result, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
			if err != nil || len(result.Issues) != 0 {
				t.Fatalf("history = %#v, %v", result, err)
			}

			parts := make(map[string]int)
			for _, match := range result.Matches {
				parts[match.Conversation.SessionID] = match.MatchingParts
			}

			if diff := cmp.Diff(map[string]int{"main": 2, "archived": 1}, parts); diff != "" {
				t.Fatalf("session matching parts (-want +got):\n%s", diff)
			}
		})
	}
}

func TestQwenSessionWithOnlySystemRecordsIsNotAnIssue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(
		t,
		root,
		"-work-project/chats/native-session.jsonl",
		qwenSystemOnlyHistory,
	)
	writeHistory(
		t,
		root,
		"-work-project/chats/other-session.jsonl",
		qwenOtherSessionHistory,
	)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("qwen"), Path: root}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	if err != nil || len(result.Issues) != 0 || len(result.Matches) != 1 {
		t.Fatalf("search = %#v, %v", result, err)
	}
}

func TestClineManifestAndConfiguredPathFiltering(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(
		t,
		root,
		"native.messages.json",
		`{"version":1,"sessionId":"native",`+
			`"updated_at":"2026-09-01T00:00:00Z",`+
			`"messages":[{"role":"user","content":"refresh token"}]}`,
	)
	writeHistory(
		t,
		root,
		"native.json",
		`{"session_id":"native","cwd":"/work/private/project",`+
			`"workspace_root":"/work/private",`+
			`"metadata":{"title":"Native title"},"messages_path":"/`+
			`outside/do-not-follow"}`,
	)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("cline"), Path: root}},
	}

	result, err := c.Search(
		t.Context(),
		history.Query{Terms: []string{"refresh"}, Dirs: []string{"/work"}},
	)
	if err != nil || len(result.Matches) != 1 ||
		result.Matches[0].Conversation.Title != "Native title" {
		t.Fatalf("manifest = %#v, %v", result, err)
	}

	result, err = c.Search(
		t.Context(),
		history.Query{Terms: []string{"refresh"}, IgnorePaths: []string{"**/private/**"}},
	)
	if err != nil || len(result.Matches) != 0 {
		t.Fatalf("ignored path = %#v, %v", result, err)
	}
}

func TestOversizedRecordDoesNotHideLaterMessages(t *testing.T) {
	t.Parallel()

	const recordBudget = 16 << 20

	body := `{"type":"session","id":"large"}` + "\n" + `{"type":"blob","data":"` + strings.Repeat(
		"x",
		recordBudget,
	) + `"}` + "\n" + `{"type":"message","message":{"role":"user","content":"after-big-record"}}` + "\n"
	path := writeHistory(t, t.TempDir(), "large.jsonl", body)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: path}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"after-big-record"}})
	if err != nil || len(result.Matches) != 1 || len(result.Issues) != 1 ||
		!result.Issues[0].IsRecord {
		t.Fatalf("oversized record = %#v, %v", result, err)
	}
}

func TestOpenClawRetainedArchives(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "main/sessions/native.jsonl.deleted.2026-09-01", treeHistory)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("openclaw"), Path: root}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	if err != nil || len(result.Matches) != 1 {
		t.Fatalf("archive search = %#v, %v", result, err)
	}

	writeHistory(
		t,
		root,
		"main/sessions/other.jsonl.reset.2026-09-01.zst",
		"compressed-placeholder",
	)

	result, err = c.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	if !errors.Is(err, history.ErrIncomplete) || len(result.Matches) != 1 ||
		!strings.Contains(result.Issues[0].Message, "compressed") {
		t.Fatalf("compressed coverage = %#v, %v", result, err)
	}
}

func TestCopilotToolRequestsAreOptIn(t *testing.T) {
	t.Parallel()

	body := copilotToolRequestHistory
	if result := searchFile(
		t,
		registry.Harness("copilot"),
		"events.jsonl",
		body,
		"request-only",
		false,
	); len(
		result.Matches,
	) != 0 {
		t.Fatal("tool request leaked into default search")
	}

	if result := searchFile(
		t,
		registry.Harness("copilot"),
		"events.jsonl",
		body,
		"request-only",
		true,
	); len(
		result.Matches,
	) != 1 {
		t.Fatal("opt-in did not search tool request")
	}
}

// directCatalog returns a catalog whose index path cannot be created, so the
// public API takes the production direct-scan path.
func directCatalog(t *testing.T, sources []history.Source) history.Catalog {
	t.Helper()
	blocker := writeHistory(
		t,
		t.TempDir(),
		"not-a-directory",
		"an index cannot live under a regular file\n",
	)

	return history.Catalog{Sources: sources, IndexPath: filepath.Join(blocker, "index.sqlite")}
}

// searchMode pairs one production search path with its name, so a behavior can be
// asserted through both the disposable index and the direct scan.
type searchMode struct {
	name    string
	catalog history.Catalog
}

func searchModes(t *testing.T, sources []history.Source) []searchMode {
	t.Helper()

	return []searchMode{
		{
			name: "indexed",
			catalog: history.Catalog{
				IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
				Sources:   sources,
			},
		},
		{name: "direct", catalog: directCatalog(t, sources)},
	}
}

func requireMatches(t *testing.T, result history.Result, err error, want int) {
	t.Helper()

	if err != nil || len(result.Matches) != want {
		t.Fatalf("search = %d matches, %v", len(result.Matches), err)
	}
}

func TestUnusableIndexPathFallsBackToDirectScan(t *testing.T) {
	t.Parallel()
	path := writeHistory(t, t.TempDir(), "session.jsonl", treeHistory)
	catalog := directCatalog(t, []history.Source{{Harness: registry.Harness("pi"), Path: path}})
	result, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh token"}})
	requireMatches(t, result, err, 1)

	if result.Matches[0].Conversation.SessionID != "native-session" {
		t.Fatalf("fallback session = %q", result.Matches[0].Conversation.SessionID)
	}

	if len(result.Sources) != 1 || result.Sources[0].Status != "searched" ||
		len(result.Issues) != 0 {
		t.Fatalf("fallback coverage = %#v", result.Sources)
	}
}

func TestDuplicateSourcesAreDeduplicated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := writeHistory(t, root, "session.jsonl", treeHistory)
	// The second spelling reaches the same file through an unclean path, so
	// deduplication has to canonicalize instead of comparing source strings.
	duplicate := root + string(
		filepath.Separator,
	) + "." + string(
		filepath.Separator,
	) + "session.jsonl"
	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: path},
			{Harness: registry.Harness("pi"), Path: duplicate},
		},
	}
	result, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	requireMatches(t, result, err, 1)

	if len(result.Sources) != 1 || result.Sources[0].Status != "searched" {
		t.Fatalf("duplicate source coverage = %#v", result.Sources)
	}

	limited, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh"}, Limit: 1})
	requireMatches(t, limited, err, 1)

	if limited.Truncated {
		t.Fatal("duplicate source consumed the result limit")
	}
}

func TestSymlinkedAliasSourcesAreDeduplicated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "session.jsonl", treeHistory)

	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: root},
			{Harness: registry.Harness("pi"), Path: alias},
		},
	}

	result, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	requireMatches(t, result, err, 1)

	if len(result.Sources) != 1 || result.Sources[0].Status != "searched" {
		t.Fatalf("symlinked alias coverage = %#v", result.Sources)
	}
}

func TestSkippedSourcesReportIncompleteCoverage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "session.jsonl", treeHistory)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: root},
			{Harness: registry.Harness("codex"), Path: root},
		},
	}
	for _, tt := range []struct {
		name   string
		query  history.Query
		reason string
	}{
		{
			name: "harness filter",
			query: history.Query{
				Terms: []string{
					"refresh",
				},
				Harnesses: []registry.Harness{
					registry.Harness(
						"cursor",
					),
				},
			},
			reason: "is not among the requested harnesses",
		},
		{
			name: "ignore list",
			query: history.Query{
				Terms: []string{
					"refresh",
				},
				IgnoreHarnesses: []registry.Harness{
					registry.Harness(
						"pi",
					),
					registry.Harness(
						"codex",
					),
				},
			},
			reason: "excluded by the ignore list",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := catalog.Search(t.Context(), tt.query)
			if !errors.Is(err, history.ErrIncomplete) || len(result.Matches) != 0 {
				t.Fatalf("uncovered search = %#v, %v", result, err)
			}

			if len(result.Sources) != 2 || len(result.Issues) != 2 {
				t.Fatalf("uncovered coverage = %#v", result)
			}

			for _, status := range result.Sources {
				if status.Status != "skipped" {
					t.Fatalf("uncovered coverage = %#v", result.Sources)
				}
			}

			if !strings.Contains(result.Issues[0].Message, tt.reason) {
				t.Fatalf("skip reason = %q, want %q", result.Issues[0].Message, tt.reason)
			}
		})
	}
}

func TestPartiallySkippedSourcesAreNotIncomplete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "session.jsonl", treeHistory)
	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources: []history.Source{
			{Harness: registry.Harness("pi"), Path: root},
			{Harness: registry.Harness("codex"), Path: root},
		},
	}
	result, err := catalog.Search(
		t.Context(),
		history.Query{
			Terms:     []string{"refresh"},
			Harnesses: []registry.Harness{registry.Harness("pi")},
		},
	)
	requireMatches(t, result, err, 1)

	if len(result.Issues) != 0 {
		t.Fatalf("partial coverage issues = %#v", result.Issues)
	}

	if len(result.Sources) != 2 || result.Sources[0].Status != "searched" ||
		result.Sources[1].Status != "skipped" {
		t.Fatalf("partial coverage statuses = %#v", result.Sources)
	}
}

func TestConversationMetadataIndependentOfToolSearch(t *testing.T) {
	t.Parallel()
	path := writeHistory(t, t.TempDir(), "session.jsonl", toolHistory)

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: path}}
	for _, mode := range searchModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			plain, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh token"}},
			)
			requireMatches(t, plain, err, 1)
			tools, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh token"}, IncludeTools: true},
			)
			requireMatches(t, tools, err, 1)

			if diff := cmp.Diff(
				plain.Matches[0].Conversation,
				tools.Matches[0].Conversation,
			); diff != "" {
				t.Fatalf("conversation metadata depends on IncludeTools (-plain +tools):\n%s", diff)
			}

			if got := plain.Matches[0].Conversation.UpdatedAt.UTC().
				Format(time.RFC3339); got != "2026-09-01T10:03:00Z" {
				t.Fatalf("conversation UpdatedAt = %s, want the tool message timestamp", got)
			}

			if got := plain.Matches[0].Conversation.Prompt; got != "refresh token" {
				t.Fatalf("conversation Prompt = %q, want the first user message", got)
			}
		})
	}
}

func TestToolExcerptsAreOptIn(t *testing.T) {
	t.Parallel()
	path := writeHistory(t, t.TempDir(), "session.jsonl", toolHistory)

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: path}}
	for _, mode := range searchModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			plain, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"tool-only"}},
			)
			requireMatches(t, plain, err, 0)
			tools, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"tool-only"}, IncludeTools: true},
			)
			requireMatches(t, tools, err, 1)

			if role := tools.Matches[0].Excerpts[0].Role; role != history.RoleToolOutput {
				t.Fatalf("tool excerpt role = %q", role)
			}
		})
	}
}

const splitToolHistory = `{"type":"session","id":"split","cwd":"/work",` +
	`"timestamp":"2026-09-01T10:00:00Z"}
{"type":"message","id":"u1","timestamp":"2026-09-01T10:01:00Z",` +
	`"message":{"role":"user","content":"fix the parser"}}
{"type":"message","id":"a1","timestamp":"2026-09-01T10:02:00Z",` +
	`"message":{"role":"assistant","content":[{"type":"text","text":"editing"},` +
	`{"type":"toolCall","name":"edit","arguments":{"patch":"call-marker"}}]}}
{"type":"message","id":"t1","timestamp":"2026-09-01T10:03:00Z",` +
	`"message":{"role":"toolResult","content":[{"type":"text","text":"output-marker"}]}}
`

func TestToolCallAndOutputRolesSelectTheirHalf(t *testing.T) {
	t.Parallel()
	path := writeHistory(t, t.TempDir(), "session.jsonl", splitToolHistory)

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: path}}
	tests := []struct {
		name   string
		query  history.Query
		call   bool
		output bool
	}{
		{"default", history.Query{}, false, false},
		{"include tool calls", history.Query{IncludeToolCalls: true}, true, false},
		{"include tools", history.Query{IncludeTools: true}, true, true},
		{"role tool", history.Query{Role: history.RoleTool}, true, true},
		{"role tool-call", history.Query{Role: history.RoleToolCall}, true, false},
		{"role tool-output", history.Query{Role: history.RoleToolOutput}, false, true},
		{
			"role tool-call with tools",
			history.Query{Role: history.RoleToolCall, IncludeTools: true},
			true,
			false,
		},
		{"role all", history.Query{Role: history.RoleAll}, false, false},
		{
			"role all with tool calls",
			history.Query{Role: history.RoleAll, IncludeToolCalls: true},
			true,
			false,
		},
		{
			"role all with tools",
			history.Query{Role: history.RoleAll, IncludeTools: true},
			true,
			true,
		},
		{
			"role user with tools",
			history.Query{Role: history.RoleUser, IncludeTools: true},
			false,
			false,
		},
	}

	for _, mode := range searchModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			for _, tt := range tests {
				for term, want := range map[string]struct {
					match bool
					role  history.Role
				}{
					"call-marker":   {tt.call, history.RoleToolCall},
					"output-marker": {tt.output, history.RoleToolOutput},
				} {
					query := tt.query
					query.Terms = []string{term}

					result, err := mode.catalog.Search(t.Context(), query)
					if err != nil ||
						len(result.Matches) != map[bool]int{false: 0, true: 1}[want.match] {
						t.Fatalf("%s %q: matches=%#v err=%v", tt.name, term, result.Matches, err)
					}

					if want.match && result.Matches[0].Excerpts[0].Role != want.role {
						t.Fatalf(
							"%s %q: excerpt role = %q, want %q",
							tt.name,
							term,
							result.Matches[0].Excerpts[0].Role,
							want.role,
						)
					}
				}
			}
		})
	}
}

func TestExcludeSubagentsMatchesInIndexedAndDirectScans(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	parent := writeHistory(
		t,
		root,
		"-work/2026-09-01T10-00-00-000Z_parent-session.jsonl",
		strings.ReplaceAll(splitToolHistory, `"id":"split"`, `"id":"parent-session"`),
	)
	child := writeHistory(
		t,
		root,
		"-work/2026-09-01T10-00-00-000Z_parent-session/Reviewer.jsonl",
		strings.ReplaceAll(splitToolHistory, `"id":"split"`, `"id":"child-session"`),
	)

	sources := []history.Source{{Harness: registry.Harness("omp"), Path: root}}
	for _, mode := range searchModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			for _, tt := range []struct {
				exclude bool
				paths   []string
			}{
				{false, []string{parent, child}},
				{true, []string{parent}},
			} {
				filter := history.Filter{ExcludeSubagents: tt.exclude}

				result, err := mode.catalog.Search(
					t.Context(),
					history.Query{Filter: filter, Terms: []string{"parser"}},
				)
				if err != nil || len(result.Issues) != 0 {
					t.Fatalf(
						"search exclude=%t: issues %#v, err %v",
						tt.exclude,
						result.Issues,
						err,
					)
				}

				listed, err := mode.catalog.List(t.Context(), history.ListQuery{Filter: filter})
				if err != nil || len(listed.Issues) != 0 {
					t.Fatalf("list exclude=%t: issues %#v, err %v", tt.exclude, listed.Issues, err)
				}

				for name, matches := range map[string][]history.Match{
					"search": result.Matches,
					"list":   listed.Matches,
				} {
					parents := map[string]string{}
					for _, match := range matches {
						parents[match.Conversation.Path] = match.Conversation.ParentSessionID
					}

					if len(parents) != len(tt.paths) || parents[parent] != "" ||
						!tt.exclude && parents[child] != "parent-session" {
						t.Fatalf(
							"%s exclude=%t parents = %q, want paths %q",
							name,
							tt.exclude,
							parents,
							tt.paths,
						)
					}
				}
			}
		})
	}
}

// orderingSources writes two matching conversations whose creation order and
// update order disagree: the older conversation was updated last. The newer
// creation is discovered first, so only the frozen ordering may decide.
func orderingSources(t *testing.T) []history.Source {
	t.Helper()

	root := t.TempDir()
	created := writeHistory(t, root, "a-recently-created.jsonl", recentlyCreatedHistory)
	updated := writeHistory(t, root, "b-recently-updated.jsonl", recentlyUpdatedHistory)

	return []history.Source{
		{Harness: registry.Harness("pi"), Path: created},
		{Harness: registry.Harness("pi"), Path: updated},
	}
}

func TestResultOrderingPrefersMostRecentlyUpdated(t *testing.T) {
	t.Parallel()

	for _, mode := range searchModes(t, orderingSources(t)) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			result, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh token"}},
			)
			requireMatches(t, result, err, 2)

			order := []string{
				result.Matches[0].Conversation.SessionID,
				result.Matches[1].Conversation.SessionID,
			}
			if order[0] != "recently-updated" || order[1] != "recently-created" {
				t.Fatalf("unlimited order = %v", order)
			}
		})
	}
}

func TestResultLimitKeepsTheMostRecentlyUpdated(t *testing.T) {
	t.Parallel()

	for _, mode := range searchModes(t, orderingSources(t)) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			limited, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh token"}, Limit: 1},
			)
			requireMatches(t, limited, err, 1)

			if limited.Matches[0].Conversation.SessionID != "recently-updated" ||
				!limited.Truncated {
				t.Fatalf("limited search = %#v", limited.Matches)
			}

			exact, err := mode.catalog.Search(
				t.Context(),
				history.Query{Terms: []string{"refresh token"}, Limit: 2},
			)
			requireMatches(t, exact, err, 2)

			if exact.Truncated {
				t.Fatal("exact limit reported truncation")
			}
		})
	}
}

func TestExcerptSpansMarkFoldedMatchesInOriginalText(t *testing.T) {
	t.Parallel()

	body := `{"type":"session","id":"s","cwd":"/work"}
{"type":"message","id":"u","message":{"role":"user","content":"İİİ Die Straße and a token, tokens"}}
`
	for _, tt := range []struct {
		name  string
		query history.Query
		want  []string
	}{
		{"folded literal", history.Query{Terms: []string{"STRASSE"}}, []string{"Straße"}},
		{"several terms", history.Query{Terms: []string{"straße", "token"}}, []string{"Straße", "token", "token"}},
		{"word", history.Query{Terms: []string{"token"}, Word: true}, []string{"token"}},
		{"regex", history.Query{Terms: []string{`tok\w+s`}, Regex: true}, []string{"tokens"}},
	} {
		result := searchQuery(t, body, tt.query)
		requireMatches(t, result, nil, 1)
		excerpt := result.Matches[0].Excerpts[0]

		got := make([]string, 0, len(excerpt.Spans))
		for _, span := range excerpt.Spans {
			got = append(got, excerpt.Text[span.Start:span.End])
		}

		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("%s spans of %q (-want +got):\n%s", tt.name, excerpt.Text, diff)
		}
	}
}

func searchQuery(t *testing.T, body string, query history.Query) history.Result {
	t.Helper()
	path := writeHistory(t, t.TempDir(), "session.jsonl", body)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: path}},
	}

	result, err := c.Search(t.Context(), query)
	if err != nil {
		t.Fatalf("search %#v: %v", query, err)
	}

	return result
}

func TestConversationPromptAndMessageCount(t *testing.T) {
	t.Parallel()

	body := environmentContextHistory
	result := searchQuery(t, body, history.Query{Terms: []string{"part"}})
	requireMatches(t, result, nil, 1)

	c := result.Matches[0].Conversation
	if c.Prompt != "Rename the parser" || c.Messages != 2 {
		t.Fatalf("prompt = %q, messages = %d", c.Prompt, c.Messages)
	}

	if got := result.Matches[0].ResumeCommand; len(got) == 0 || got[len(got)-1] != c.Path {
		t.Fatalf("resume command = %q", got)
	}
}

func TestEmptyHistoryFileIsNotAnIssue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeHistory(t, root, "empty.jsonl", "")
	writeHistory(t, root, "session.jsonl", treeHistory)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
	}

	result, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}})
	if err != nil || len(result.Issues) != 0 || len(result.Matches) != 1 {
		t.Fatalf("search = %#v, %v", result, err)
	}
}

func TestStreamReportsMatchesAndStops(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for _, id := range []string{"a", "b", "c"} {
		writeHistory(t, root, id+".jsonl", strings.ReplaceAll(treeHistory, "native-session", id))
	}

	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
	}

	for _, stop := range []int{0, 1} {
		var seen []history.Match

		result, err := c.Stream(
			t.Context(),
			history.Query{Terms: []string{"refresh"}},
			func(match history.Match) bool {
				seen = append(seen, match)
				return stop == 0 || len(seen) < stop
			},
		)

		want := 3
		if stop > 0 {
			want = stop
		}

		if err != nil || len(seen) != want || len(result.Matches) != 0 ||
			len(seen[0].Excerpts) == 0 {
			t.Fatalf("stop after %d: streamed %d, result %#v, %v", stop, len(seen), result, err)
		}
	}

	for _, query := range []history.Query{
		{
			Terms: []string{
				"x",
			},
			Limit: 1,
		},
		{
			Terms: []string{
				"x",
			},
			Sort: history.SortCreated,
		},
	} {
		if _, err := c.Stream(
			t.Context(),
			query,
			func(history.Match) bool { return true },
		); !errors.Is(
			err,
			history.ErrInvalidQuery,
		) {
			t.Fatalf("stream accepted %#v: %v", query, err)
		}
	}
}

func TestRefreshReportsProgressAndWarmsIndex(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for _, id := range []string{"a", "b"} {
		writeHistory(t, root, id+".jsonl", strings.ReplaceAll(treeHistory, "native-session", id))
	}

	var last history.Progress

	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: root}},
		Progress:  func(p history.Progress) { last = p },
	}

	result, err := c.Refresh(t.Context())
	if err != nil || len(result.Matches) != 0 || last.Total != 2 || last.Done != 2 ||
		last.Refreshed != 2 {
		t.Fatalf("refresh = %#v, last progress %#v, %v", result, last, err)
	}

	if _, err := c.Search(
		t.Context(),
		history.Query{Terms: []string{"refresh"}},
	); err != nil || last.Refreshed != 0 ||
		last.Done != 2 {
		t.Fatalf("warm search progress = %#v, %v", last, err)
	}
}

func TestResultsCarryNativeTitlesFromTitleFiles(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	writeHistory(
		t,
		filepath.Join(sessions, "2026"),
		"rollout-session.jsonl",
		codexRolloutHistory,
	)
	writeHistory(
		t,
		home,
		"session_index.jsonl",
		`{"id":"native-session","thread_name":"Native thread"}`+"\n",
	)
	c := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("codex"), Path: sessions}},
	}
	requireTitle := func(name string, matches []history.Match, err error) {
		t.Helper()

		if err != nil || len(matches) != 1 || matches[0].Conversation.Title != "Native thread" {
			t.Fatalf("%s = %#v, %v", name, matches, err)
		}
	}
	searched, err := c.Search(t.Context(), history.Query{Terms: []string{"refresh"}, Limit: 1})
	requireTitle("search", searched.Matches, err)
	listed, err := c.List(t.Context(), history.ListQuery{})
	requireTitle("list", listed.Matches, err)

	var streamed []history.Match

	_, err = c.Stream(
		t.Context(),
		history.Query{Terms: []string{"refresh"}},
		func(m history.Match) bool {
			streamed = append(streamed, m)
			return true
		},
	)
	requireTitle("stream", streamed, err)
}

func TestDefaultSourcesRequireHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		t.Skipf("platform reports home directory %q without HOME", home)
	}

	t.Chdir(t.TempDir())

	sources, err := history.DefaultSources()
	if err == nil {
		t.Fatalf("DefaultSources without a home directory = %v, want an error", sources)
	}
}

func TestDefaultSourcesAreAbsoluteWithPaddedHome(t *testing.T) {
	t.Setenv("HOME", "  "+t.TempDir()+"\n")

	sources, err := history.DefaultSources()
	if err != nil {
		t.Fatalf("DefaultSources: %v", err)
	}

	if len(sources) == 0 {
		t.Fatal("DefaultSources returned no sources")
	}

	for _, source := range sources {
		if !filepath.IsAbs(source.Path) {
			t.Errorf("%s source path %q is not absolute", source.Harness, source.Path)
		}
	}
}

func lastMessageCatalog(t *testing.T, body string) (history.Catalog, string) {
	t.Helper()
	path := writeHistory(t, t.TempDir(), "session.jsonl", body)

	return history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: path}},
	}, path
}

func TestLastMessageJoinsTheTextOfTheLatestMessageOfTheRole(t *testing.T) {
	t.Parallel()
	c, _ := lastMessageCatalog(t, reportHistory)

	assistant, found, err := c.LastMessage(t.Context(), "report-session", history.RoleAssistant)
	if err != nil || !found || assistant.Text != "Fixed the redirect.\n**Evidence**\n- shot.png" {
		t.Fatalf("assistant message = %q, %v, %v", assistant.Text, found, err)
	}

	user, found, err := c.LastMessage(t.Context(), "report-session", history.RoleUser)
	if err != nil || !found || user.Text != "Go on" {
		t.Fatalf("user message = %q, %v, %v", user.Text, found, err)
	}
}

func TestLastMessageReadsTheHistoryAsItIsNow(t *testing.T) {
	t.Parallel()

	c, path := lastMessageCatalog(t, reportHistory)
	if _, err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	appended := reportHistory + `{"type":"message","id":"a3","message":{"role":"assistant",` +
		`"content":"Pushed the branch."}}` + "\n"
	if err := os.WriteFile(path, []byte(appended), 0o600); err != nil {
		t.Fatal(err)
	}

	message, found, err := c.LastMessage(t.Context(), "report-session", history.RoleAssistant)
	if err != nil || !found || message.Text != "Pushed the branch." {
		t.Fatalf("message after append = %q, %v, %v", message.Text, found, err)
	}
}

func TestLastMessageIsNotFoundForAnotherSessionOrAMissingRole(t *testing.T) {
	t.Parallel()
	c, _ := lastMessageCatalog(t, `{"type":"session","id":"quiet-session","cwd":"/work"}
{"type":"message","id":"u1","message":{"role":"user","content":"Hello"}}
`)

	for _, session := range []string{"quiet-session", "other-session"} {
		message, found, err := c.LastMessage(t.Context(), session, history.RoleAssistant)
		if err != nil || found {
			t.Fatalf(
				"%s assistant message = %q, %v, %v; want not found",
				session,
				message.Text,
				found,
				err,
			)
		}
	}
}

func TestLastMessageRejectsAMissingSessionOrAnUnknownRole(t *testing.T) {
	t.Parallel()
	c, _ := lastMessageCatalog(t, reportHistory)

	for _, query := range []struct {
		session string
		role    history.Role
	}{
		{session: "", role: history.RoleAssistant},
		{session: "report-session", role: history.RoleTool},
	} {
		if _, _, err := c.LastMessage(
			t.Context(),
			query.session,
			query.role,
		); !errors.Is(err, history.ErrInvalidQuery) {
			t.Fatalf(
				"LastMessage(%q, %q) error = %v, want ErrInvalidQuery",
				query.session,
				query.role,
				err,
			)
		}
	}
}

func TestTitlesMatchWithoutARole(t *testing.T) {
	t.Parallel()

	tree := writeHistory(t, t.TempDir(), "session.jsonl", treeHistory)
	kimi := t.TempDir()
	session := "sessions/wd_project_0123456789ab/native-session/"
	writeHistory(t, kimi, session+"state.json", `{"id":"native-session","title":"Authentication `+
		`work","titleKind":"custom","cwd":"/work/example-project"}`)
	writeHistory(t, kimi, session+"agents/main/wire.jsonl", kimiWireHistory)

	for _, source := range []history.Source{
		{Harness: registry.Harness("pi"), Path: tree},
		{Harness: registry.Harness("kimi-code"), Path: kimi},
	} {
		for _, mode := range searchModes(t, []history.Source{source}) {
			for _, test := range []struct {
				query   history.Query
				matches int
			}{
				{history.Query{Terms: []string{"authentication"}}, 1},
				{history.Query{Terms: []string{"authentication"}, Role: history.RoleAll}, 1},
				{history.Query{Terms: []string{"authentication"}, Role: history.RoleUser}, 0},
				{history.Query{Terms: []string{"authentication", "refresh"}}, 1},
				{history.Query{Terms: []string{"refresh"}, Exclude: []string{"authentication"}}, 0},
			} {
				result, err := mode.catalog.Search(t.Context(), test.query)
				if err != nil || len(result.Matches) != test.matches {
					t.Fatalf(
						"%s %s %#v: %d matches, %v",
						source.Harness,
						mode.name,
						test.query,
						len(result.Matches),
						err,
					)
				}

				if test.matches == 1 && len(test.query.Terms) == 1 &&
					(result.Matches[0].MatchingParts != 0 || len(result.Matches[0].Excerpts) != 0) {
					t.Fatalf(
						"%s %s title-only match = %#v",
						source.Harness,
						mode.name,
						result.Matches[0],
					)
				}
			}
		}
	}
}

func TestNoRefreshSearchesTheIndexAsStored(t *testing.T) {
	t.Parallel()

	path := writeHistory(t, t.TempDir(), "session.jsonl", treeHistory)
	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("pi"), Path: path}},
	}
	stored := history.Query{
		Terms:     []string{"refresh token"},
		NoRefresh: true,
	}

	result, err := catalog.Search(t.Context(), stored)
	if !errors.Is(err, history.ErrIndexUnavailable) || !result.IndexUnavailable ||
		len(result.Matches) != 0 {
		t.Fatalf("search without an index = %#v, %v", result, err)
	}

	if _, err := os.Stat(catalog.IndexPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("search without an index created it: %v", err)
	}

	refreshed, err := catalog.Search(t.Context(), history.Query{Terms: []string{"refresh token"}})
	requireMatches(t, refreshed, err, 1)

	appended := `{"type":"message","id":"u2","timestamp":"2026-09-01T00:00:03Z",` +
		`"message":{"role":"user","content":"walrus refresh token"}}` + "\n"

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := file.WriteString(appended); err != nil {
		t.Fatal(err)
	}

	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	result, err = catalog.Search(t.Context(), stored)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(
		refreshed.Matches,
		result.Matches,
	); diff != "" || len(result.Refresh) != 1 || result.Refresh[0].Reparsed != 0 {
		t.Fatalf("stored search (-refreshed +stored):\n%s\nrefresh=%#v", diff, result.Refresh)
	}

	walrus := history.Query{Terms: []string{"walrus"}, NoRefresh: true}
	result, err = catalog.Search(t.Context(), walrus)
	requireMatches(t, result, err, 0)

	listed, err := catalog.List(
		t.Context(),
		history.ListQuery{NoRefresh: true},
	)
	requireMatches(t, listed, err, 1)

	walrus.NoRefresh = false
	result, err = catalog.Search(t.Context(), walrus)
	requireMatches(t, result, err, 1)
}

// snapshotModes adds a search of the stored index to the refreshing and
// direct searches, refreshing the index first so the snapshot is current.
func snapshotModes(t *testing.T, sources []history.Source) []searchMode {
	t.Helper()

	modes := searchModes(t, sources)
	stored := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   sources,
	}

	if _, err := stored.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	return append(modes, searchMode{name: "snapshot", catalog: stored})
}

func (mode searchMode) search(t *testing.T, query history.Query) history.Result {
	t.Helper()

	query.NoRefresh = mode.name == "snapshot"

	result, err := mode.catalog.Search(t.Context(), query)
	if err != nil || len(result.Issues) != 0 {
		t.Fatalf("%s search %#v: issues %#v, err %v", mode.name, query, result.Issues, err)
	}

	return result
}

func (mode searchMode) list(t *testing.T, query history.ListQuery) history.Result {
	t.Helper()

	query.NoRefresh = mode.name == "snapshot"

	result, err := mode.catalog.List(t.Context(), query)
	if err != nil || len(result.Issues) != 0 {
		t.Fatalf("%s list %#v: issues %#v, err %v", mode.name, query, result.Issues, err)
	}

	return result
}

func matchedSessions(result history.Result) []string {
	sessions := make([]string, 0, len(result.Matches))
	for _, match := range result.Matches {
		sessions = append(sessions, match.Conversation.SessionID)
	}

	slices.Sort(sessions)

	return sessions
}

func toolCallHistory(id string, call string) string {
	return `{"type":"session","id":"` + id + `","cwd":"/work","timestamp":"2026-09-01T10:00:00Z"}
{"type":"message","id":"u1","timestamp":"2026-09-01T10:01:00Z","message":{"role":"user","content":"fix the parser"}}
{"type":"message","id":"a1","timestamp":"2026-09-01T10:02:00Z","message":{"role":"assistant","content":[` +
		call + `]}}
`
}

func TestToolFiltersSelectConversationsThroughTheirToolCalls(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeHistory(t, root, "edit.jsonl", toolCallHistory(
		"edited",
		`{"type":"toolCall","name":"Edit","arguments":{"path":"/work/models/Field.py","patch":"x"}}`,
	))
	writeHistory(t, root, "read.jsonl", toolCallHistory(
		"read",
		`{"type":"toolCall","name":"read_file","arguments":{"file_path":"/work/README.md"}}`,
	))
	writeHistory(
		t,
		root,
		"plain.jsonl",
		toolCallHistory("plain", `{"type":"text","text":"no tools"}`),
	)

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: root}}
	for _, mode := range snapshotModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			for _, test := range []struct {
				filter history.Filter
				want   []string
			}{
				{history.Filter{Files: []string{"FIELD.py"}}, []string{"edited"}},
				{history.Filter{Files: []string{"models/"}}, []string{"edited"}},
				{history.Filter{Files: []string{"field.py", "readme"}}, []string{"edited", "read"}},
				{history.Filter{Tools: []string{"EDIT"}}, []string{"edited"}},
				{history.Filter{Tools: []string{"bash", "read_file"}}, []string{"read"}},
				{history.Filter{Files: []string{"field.py"}, Tools: []string{"edit"}}, []string{"edited"}},
				{history.Filter{Files: []string{"field.py"}, Tools: []string{"read_file"}}, []string{}},
				{history.Filter{Files: []string{"edit"}}, []string{}},
			} {
				searched := mode.search(
					t,
					history.Query{Filter: test.filter, Terms: []string{"parser"}},
				)
				listed := mode.list(t, history.ListQuery{Filter: test.filter})

				for name, result := range map[string]history.Result{"search": searched, "list": listed} {
					if diff := cmp.Diff(test.want, matchedSessions(result)); diff != "" {
						t.Errorf("%s %#v (-want +got):\n%s", name, test.filter, diff)
					}
				}

				for _, match := range searched.Matches {
					for _, excerpt := range match.Excerpts {
						if excerpt.Role != history.RoleUser {
							t.Errorf("filter %#v searched tool text: %#v", test.filter, excerpt)
						}
					}
				}
			}
		})
	}
}

func TestToolCallSearchReadsTheStoredIndex(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 4090) + " beyond-cap"
	path := writeHistory(t, t.TempDir(), "session.jsonl", toolCallHistory(
		"calls",
		`{"type":"toolCall","name":"edit","arguments":{"patch":"call-marker"}},`+
			`{"type":"toolCall","name":"write","arguments":{"content":"`+long+`"}}`,
	))

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: path}}
	for _, mode := range snapshotModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			for _, query := range []history.Query{
				{Terms: []string{"call-marker"}, IncludeToolCalls: true},
				{Terms: []string{"call-marker"}, Role: history.RoleToolCall},
				{Terms: []string{"call-marker", "parser"}, IncludeToolCalls: true},
			} {
				result := mode.search(t, query)
				if len(result.Matches) != 1 ||
					!slices.ContainsFunc(
						result.Matches[0].Excerpts,
						func(excerpt history.Excerpt) bool {
							return excerpt.Role == history.RoleToolCall &&
								strings.Contains(excerpt.Text, "call-marker")
						},
					) {
					t.Fatalf("query %#v = %#v", query, result.Matches)
				}
			}

			for _, query := range []history.Query{
				{Terms: []string{"call-marker"}},
				{Terms: []string{"beyond-cap"}, IncludeToolCalls: true},
				{Terms: []string{"call-marker"}, Role: history.RoleUser, IncludeToolCalls: true},
			} {
				if result := mode.search(t, query); len(result.Matches) != 0 {
					t.Fatalf("query %#v matched %#v", query, result.Matches)
				}
			}
		})
	}

	stored := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   sources,
	}
	if _, err := stored.Search(
		t.Context(),
		history.Query{
			Terms:        []string{"call-marker"},
			IncludeTools: true,
			NoRefresh:    true,
		},
	); !errors.Is(err, history.ErrInvalidQuery) {
		t.Fatalf("snapshot tool output search error = %v", err)
	}
}

func TestAnyOfGroupsRequireOneTermOfEachGroup(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	for id, messages := range map[string][]string{
		"together": {"iceaxe stores jsonb"},
		"apart":    {"pgcrud migration", "is_json check"},
		"one":      {"iceaxe only"},
		"short":    {"ab migration", "is_json"},
	} {
		var body strings.Builder
		body.WriteString(
			`{"type":"session","id":"` + id + `","cwd":"/work","timestamp":"2026-09-01T10:00:00Z"}` + "\n",
		)

		for n, text := range messages {
			body.WriteString(`{"type":"message","id":"m` + strconv.Itoa(n) +
				`","timestamp":"2026-09-01T10:01:00Z","message":{"role":"user","content":"` + text + `"}}` + "\n")
		}

		writeHistory(t, root, id+".jsonl", body.String())
	}

	groups := [][]string{{"iceaxe", "pgcrud"}, {"jsonb", "is_json"}}
	sources := []history.Source{{Harness: registry.Harness("pi"), Path: root}}

	for _, mode := range snapshotModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			for _, test := range []struct {
				query history.Query
				want  []string
			}{
				{history.Query{AnyGroups: groups}, []string{"apart", "together"}},
				{history.Query{AnyGroups: groups, SameMessage: true}, []string{"together"}},
				{history.Query{Terms: []string{"migration"}, AnyGroups: groups}, []string{"apart"}},
				{history.Query{AnyGroups: groups, Exclude: []string{"pgcrud"}}, []string{"together"}},
				{history.Query{AnyGroups: [][]string{{"ab", "zz"}, {"is_json"}}}, []string{"short"}},
				{
					history.Query{AnyGroups: [][]string{{"ice.xe", "pgc[r]ud"}}, Regex: true},
					[]string{"apart", "one", "together"},
				},
				{history.Query{AnyGroups: groups, Sort: history.SortRelevance}, []string{"apart", "together"}},
			} {
				result := mode.search(t, test.query)
				if diff := cmp.Diff(test.want, matchedSessions(result)); diff != "" {
					t.Errorf("%#v (-want +got):\n%s", test.query, diff)
				}
			}
		})
	}
}

// subagentHistories writes an omp session whose subagent alone mentions the
// marker, and an orphaned subagent of a session that is not present.
func subagentHistories(t *testing.T) (string, string, string) {
	t.Helper()

	root := t.TempDir()
	session := "-work/2026-09-01T10-00-00-000Z_parent-session"
	parent := writeHistory(t, root, session+".jsonl", toolCallHistory(
		"parent-session",
		`{"type":"text","text":"delegating the review"}`,
	))
	child := writeHistory(t, root, session+"/Reviewer.jsonl", toolCallHistory(
		"child-session",
		`{"type":"text","text":"reviewer-marker found"},`+
			`{"type":"toolCall","name":"edit","arguments":{"path":"/work/field.py"}}`,
	))
	writeHistory(
		t,
		root,
		"-work/2026-09-01T11-00-00-000Z_missing-session/Orphan.jsonl",
		toolCallHistory(
			"orphan-session",
			`{"type":"text","text":"reviewer-marker too"}`,
		),
	)

	return root, parent, child
}

func TestGroupSubagentsFoldsSubagentsIntoTheirParents(t *testing.T) {
	t.Parallel()

	root, parent, child := subagentHistories(t)
	sources := []history.Source{{Harness: registry.Harness("omp"), Path: root}}
	grouped := history.Filter{GroupSubagents: true}

	for _, mode := range snapshotModes(t, sources) {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			separate := mode.search(t, history.Query{Terms: []string{"reviewer-marker"}})
			if diff := cmp.Diff(
				[]string{"child-session", "orphan-session"},
				matchedSessions(separate),
			); diff != "" {
				t.Fatalf("ungrouped (-want +got):\n%s", diff)
			}

			for _, query := range []history.Query{
				{Filter: grouped, Terms: []string{"reviewer-marker"}},
				{Filter: grouped, Terms: []string{"reviewer-marker"}, Limit: 1, Sort: history.SortCreated},
				{Filter: grouped, Terms: []string{"reviewer-marker", "delegating"}},
			} {
				result := mode.search(t, query)

				found := map[string]history.Match{}
				for _, match := range result.Matches {
					found[match.Conversation.SessionID] = match
				}

				folded, ok := found["parent-session"]
				if !ok || folded.Conversation.Path != parent ||
					!slices.ContainsFunc(folded.Excerpts, func(excerpt history.Excerpt) bool {
						return excerpt.Path == child &&
							strings.Contains(excerpt.Text, "reviewer-marker")
					}) || found["child-session"].Conversation.SessionID != "" {
					t.Fatalf("grouped %#v = %#v", query, result.Matches)
				}

				for _, excerpt := range folded.Excerpts {
					if excerpt.Path == parent {
						t.Fatalf("own excerpt names its conversation's path: %#v", excerpt)
					}
				}

				if len(query.Terms) == 1 && query.Limit == 0 &&
					found["orphan-session"].Conversation.SessionID == "" {
					t.Fatalf("grouping dropped an orphaned subagent: %#v", result.Matches)
				}
			}

			excluded := mode.search(t, history.Query{
				Filter:  grouped,
				Terms:   []string{"reviewer-marker"},
				Exclude: []string{"delegating"},
			})
			if diff := cmp.Diff([]string{"orphan-session"}, matchedSessions(excluded)); diff != "" {
				t.Fatalf("parent exclusion (-want +got):\n%s", diff)
			}

			touched := grouped
			touched.Files = []string{"field.py"}

			for name, result := range map[string]history.Result{
				"list":           mode.list(t, history.ListQuery{Filter: grouped}),
				"list with file": mode.list(t, history.ListQuery{Filter: touched}),
			} {
				want := []string{"orphan-session", "parent-session"}
				if name == "list with file" {
					want = []string{"parent-session"}
				}

				if diff := cmp.Diff(want, matchedSessions(result)); diff != "" {
					t.Fatalf("%s (-want +got):\n%s", name, diff)
				}
			}
		})
	}
}

func TestNoRefreshCountsEveryStoredHistory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for n := range 12 {
		writeHistory(t, root, "plain-"+strconv.Itoa(n)+".jsonl", toolCallHistory(
			"plain-"+strconv.Itoa(n),
			`{"type":"text","text":"ordinary reply"}`,
		))
	}

	writeHistory(
		t,
		root,
		"rare.jsonl",
		toolCallHistory("rare", `{"type":"text","text":"rare-marker"}`),
	)

	sources := []history.Source{{Harness: registry.Harness("pi"), Path: root}}

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   sources,
	}
	if _, err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	refreshed, err := catalog.Search(t.Context(), history.Query{Terms: []string{"rare-marker"}})
	requireMatches(t, refreshed, err, 1)

	stored, err := catalog.Search(
		t.Context(),
		history.Query{Terms: []string{"rare-marker"}, NoRefresh: true},
	)
	requireMatches(t, stored, err, 1)

	if diff := cmp.Diff(
		refreshed.Sources,
		stored.Sources,
	); diff != "" ||
		stored.Sources[0].Files != 13 {
		t.Fatalf("snapshot coverage (-refreshed +stored):\n%s", diff)
	}
}
