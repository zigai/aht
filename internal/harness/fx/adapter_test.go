package fx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestPayloadDefaultsAndCompatibility(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	adapter := New()

	raw := json.RawMessage(`{
		"session_id": "fx-ses-1",
		"transcript_path": null,
		"cwd": "/repo",
		"permission_mode": "auto",
		"hook_event_name": "SessionStart",
		"source": "resume",
		"fx_surface": "interactive",
		"fx_turn_id": 3,
		"agent_id": "2"
	}`)
	if !adapter.PayloadCompatible(raw) {
		t.Fatal("expected fx hook payload to be compatible")
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}

	defaults, err := adapter.PayloadDefaults(payload)
	if err != nil {
		t.Fatalf("PayloadDefaults error: %v", err)
	}

	wantPath := filepath.Join(home, "sessions", "v2", "fx-ses-1", "log.jsonl")
	if defaults.SessionID != "fx-ses-1" || defaults.SessionPath != wantPath ||
		defaults.CWD != "/repo" || defaults.Event != "SessionStart" {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}

	if defaults.Attributes["fx_surface"] != "interactive" ||
		defaults.Attributes["fx_turn_id"] != "3" {
		t.Fatalf("unexpected attributes: %+v", defaults.Attributes)
	}

	lifecycle := adapter.LifecycleDefaults(defaults.Event, defaults.Attributes)
	if lifecycle.Lifecycle != registry.NativeLifecycleResume {
		t.Fatalf("Lifecycle = %q, want %q", lifecycle.Lifecycle, registry.NativeLifecycleResume)
	}
}

func TestActivityDetail(t *testing.T) {
	t.Parallel()

	adapter := New()

	if got := adapter.ActivityDetail(
		"PermissionRequest",
		registry.ActivityWaiting,
		nil,
	); got == nil ||
		*got != registry.ActivityDetailPermission {
		t.Fatalf("PermissionRequest detail = %v, want permission", got)
	}

	if got := adapter.ActivityDetail(
		"Notification",
		registry.ActivityWaiting,
		map[string]string{"fx_notification_type": "question_prompt"},
	); got == nil || *got != registry.ActivityDetailQuestion {
		t.Fatalf("question Notification detail = %v, want question", got)
	}

	if got := adapter.ActivityDetail(
		"PermissionRequest",
		registry.ActivityRunning,
		nil,
	); got != nil {
		t.Fatalf("running detail = %v, want nil", *got)
	}
}

func TestProcessSessionIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	adapter := New()

	tests := []struct {
		name   string
		args   []string
		wantOK bool
		wantID string
	}{
		{
			name:   "resume flag",
			args:   []string{"fx", "--resume", "ses-123"},
			wantOK: true,
			wantID: "ses-123",
		},
		{
			name:   "short resume flag",
			args:   []string{"fx", "-r", "ses-456"},
			wantOK: true,
			wantID: "ses-456",
		},
		{
			name:   "session resume subcommand",
			args:   []string{"fx", "session", "resume", "ses-789"},
			wantOK: true,
			wantID: "ses-789",
		},
		{
			name:   "resume last is not a concrete id",
			args:   []string{"fx", "--resume", "last"},
			wantOK: false,
		},
		{
			name:   "resume folder path is not an id",
			args:   []string{"fx", "--resume", "/tmp/project"},
			wantOK: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := adapter.ProcessSessionIdentity(processinfo.Process{
				Args: test.args,
				CWD:  "/repo",
			})
			if ok != test.wantOK {
				t.Fatalf("ProcessSessionIdentity(%v) ok = %t, want %t", test.args, ok, test.wantOK)
			}

			if got.SessionID != test.wantID {
				t.Fatalf("SessionID = %q, want %q", got.SessionID, test.wantID)
			}

			if test.wantOK {
				wantPath := filepath.Join(home, "sessions", "v2", test.wantID, "log.jsonl")
				if got.SessionPath != wantPath {
					t.Fatalf("SessionPath = %q, want %q", got.SessionPath, wantPath)
				}
			}
		})
	}
}

func TestTranscriptAndTitles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	v2Dir := filepath.Join(home, "sessions", "v2")
	sessionDir := filepath.Join(v2Dir, "fx-ses-hist")

	blobsDir := filepath.Join(sessionDir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	blobDigest := strings.Repeat("a", 64)
	if err := os.WriteFile(
		filepath.Join(blobsDir, blobDigest),
		[]byte("full-blob-tool-output"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	indexContent := `{"op":"put","id":"fx-ses-hist","role":"root","host":"ask","title":"Initial title"}` + "\n" +
		`{"op":"put","id":"fx-ses-hist","role":"root","host":"ask","title":"Refactor hook trust"}` + "\n"
	if err := os.WriteFile(
		filepath.Join(v2Dir, "index.jsonl"),
		[]byte(indexContent),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(sessionDir, "log.jsonl")
	lines := []string{
		`{"v":1,"seq":1,"ts":1765360800000,"kind":"session_created","id":"fx-ses-hist",` +
			`"workspace":"/repo/fx-app","role":"child","host":"ask","parent":"fx-parent-1"}`,
		`{"v":1,"seq":2,"ts":1765360800100,"kind":"set","key":"prefs",` +
			`"value":{"model":"anthropic/claude-sonnet-4-6"}}`,
		`{"v":1,"seq":3,"ts":1765360801000,"kind":"item","turn":1,"type":"user",` +
			`"data":{"text":"Audit the trust check"}}`,
		`{"v":1,"seq":4,"ts":1765360801500,"kind":"item","turn":1,"type":"toolbox_menu",` +
			`"data":{"text":"<toolbox>ignored</toolbox>"}}`,
		`{"v":1,"seq":5,"ts":1765360801800,"kind":"item","turn":1,"type":"tool_running",` +
			`"data":{"call_id":"c1","tool_name":"shell",` +
			`"arguments_json":"{\"action\":\"run\",\"command\":\"go test\"}"}}`,
		`{"v":1,"seq":6,"ts":1765360802000,"kind":"item","turn":1,"type":"tool_call",` +
			`"data":{"call_id":"c1","tool_name":"shell",` +
			`"arguments_json":"{\"action\":\"run\",\"command\":\"go test\"}"}}`,
		`{"v":1,"seq":7,"ts":1765360803000,"kind":"item","turn":1,"type":"tool_result",` +
			`"data":{"call_id":"c1","tool_name":"shell","status":"success",` +
			`"artifact_ref":"result-` + blobDigest + `.txt","stored_bytes":21,"preview":"short"}}`,
		`{"v":1,"seq":8,"ts":1765360804000,"kind":"item","turn":1,"type":"assistant",` +
			`"data":{"text":"All checks pass."}}`,
		`{"v":1,"seq":9,"ts":1765360805000,"kind":"set","key":"title","value":"Refactor hook trust"}`,
		`{"v":1,"seq":10,"ts":1765360806000,"kind":"closed"}`,
	}

	adapter := New()

	titles, err := adapter.SessionTitles(t.Context(), []registry.ObservationIdentity{
		{SessionID: "fx-ses-hist", SessionPath: logPath},
	})
	if err != nil {
		t.Fatalf("SessionTitles error: %v", err)
	}

	if !slices.Equal(titles, []string{"Refactor hook trust"}) {
		t.Fatalf("SessionTitles = %v, want [Refactor hook trust]", titles)
	}

	var (
		conv       = transcript.Conversation{Path: logPath}
		recognized bool
		roles      []string
		texts      []string
	)

	dec := &transcript.Decoder{
		Conversation: &conv,
		Recognized:   &recognized,
		IncludeTools: true,
		Emit: func(_ context.Context, role string, text string, _ string, _ int, _ time.Time) {
			roles = append(roles, role)
			texts = append(texts, text)
		},
	}

	reader := adapter.Transcript()
	reader.Initialize(dec)

	for i, line := range lines {
		var record transcript.Record
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}

		reader.Record(t.Context(), dec, record, i+1)
	}

	if !recognized {
		t.Fatal("expected transcript to be recognized")
	}

	if conv.SessionID != "fx-ses-hist" || conv.ParentSessionID != "fx-parent-1" ||
		conv.Title != "Refactor hook trust" || conv.CWD != "/repo/fx-app" ||
		conv.Model != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("unexpected conversation metadata: %+v", conv)
	}

	wantRoles := []string{"user", transcript.ToolCallRole, transcript.ToolOutputRole, "assistant"}
	if !slices.Equal(roles, wantRoles) {
		t.Fatalf("emitted roles = %v, want %v", roles, wantRoles)
	}

	if texts[2] != "full-blob-tool-output" {
		t.Fatalf("tool output = %q, want full-blob-tool-output from blob", texts[2])
	}
}

func TestSessionPathRejectsPathTraversal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	for _, bad := range []string{"", ".", "..", "last", "../escape", "a/b", `a\b`} {
		if got := fxSessionPath(bad); got != "" {
			t.Fatalf("fxSessionPath(%q) = %q, want empty", bad, got)
		}
	}

	want := filepath.Join(home, "sessions", "v2", "ses-ok", "log.jsonl")
	if got := fxSessionPath("ses-ok"); got != want {
		t.Fatalf("fxSessionPath(ses-ok) = %q, want %q", got, want)
	}
}

func TestLocationsFollowEnvironmentOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	adapter := New()

	globalOnly := adapter.Locations("")
	hasGlobalSettings := false
	hasProjectConfig := false

	for _, loc := range globalOnly {
		if loc.Path == filepath.Join(home, "settings.json") {
			hasGlobalSettings = true
		}

		if loc.Scope == "project" {
			hasProjectConfig = true
		}
	}

	if !hasGlobalSettings {
		t.Fatalf(
			"expected %s in global locations: %+v",
			filepath.Join(home, "settings.json"),
			globalOnly,
		)
	}

	if hasProjectConfig {
		t.Fatalf("expected no project locations when projectDir is empty: %+v", globalOnly)
	}

	projectDir := filepath.Join(home, "repo")
	withProject := adapter.Locations(projectDir)

	hasProjectFX := false

	for _, loc := range withProject {
		if loc.Path == filepath.Join(projectDir, ".fx.json") {
			hasProjectFX = true
		}
	}

	if !hasProjectFX {
		t.Fatalf("expected project .fx.json in locations: %+v", withProject)
	}
}

func TestTranscriptEdgeCasesAndTitleFallbacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)

	v2Dir := filepath.Join(home, "sessions", "v2")
	logOnlyDir := filepath.Join(v2Dir, "ses-log-only")

	userFallbackDir := filepath.Join(v2Dir, "ses-user-only")
	for _, dir := range []string{logOnlyDir, userFallbackDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Tombstoned in index.jsonl, so SessionTitles falls back to log.jsonl set/title.
	indexContent := `{"op":"put","id":"ses-log-only","title":"Stale"}` + "\n" +
		`{"op":"del","id":"ses-log-only"}` + "\n"
	if err := os.WriteFile(
		filepath.Join(v2Dir, "index.jsonl"),
		[]byte(indexContent),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	logOnly := `{"v":1,"seq":1,"ts":1765360800000,"kind":"set","key":"title","value":"Title from log"}` + "\n"
	if err := os.WriteFile(
		filepath.Join(logOnlyDir, "log.jsonl"),
		[]byte(logOnly),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	userOnly := `{"v":1,"seq":1,"ts":1765360800000,"kind":"item","turn":1,"type":"user",` +
		`"data":{"text":"First user prompt"}}` + "\n"
	if err := os.WriteFile(
		filepath.Join(userFallbackDir, "log.jsonl"),
		[]byte(userOnly),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	adapter := New()

	titles, err := adapter.SessionTitles(t.Context(), []registry.ObservationIdentity{
		{SessionID: "ses-log-only"},
		{SessionID: "ses-user-only"},
		{SessionID: "../escape"},
	})
	if err != nil {
		t.Fatalf("SessionTitles error: %v", err)
	}

	if !slices.Equal(titles, []string{"Title from log", "First user prompt", ""}) {
		t.Fatalf("SessionTitles = %v", titles)
	}

	reader := adapter.Transcript()
	for _, skipped := range []string{".tmp", ".trash", "blobs"} {
		if !reader.SkipDirectory(skipped) {
			t.Fatalf("expected SkipDirectory(%q) = true", skipped)
		}
	}

	if reader.SkipDirectory("ses-log-only") {
		t.Fatal("expected SkipDirectory(ses-log-only) = false")
	}

	// ToolCalls without IncludeTools emits call only, skips output, and
	// decodes steering + interrupted assistant text.
	var (
		conv = transcript.Conversation{
			Path: filepath.Join(v2Dir, "ses-dir-fallback", "log.jsonl"),
		}
		recognized bool
		roles      []string
	)

	dec := &transcript.Decoder{
		Conversation:     &conv,
		Recognized:       &recognized,
		IncludeTools:     false,
		IncludeToolCalls: true,
		Emit: func(_ context.Context, role string, _ string, _ string, _ int, _ time.Time) {
			roles = append(roles, role)
		},
	}

	reader.Initialize(dec)

	if conv.SessionID != "ses-dir-fallback" || recognized {
		t.Fatalf("Initialize: id=%q recognized=%t", conv.SessionID, recognized)
	}

	for i, raw := range []string{
		`{"v":1,"seq":1,"ts":1765360801000,"kind":"item","turn":1,"type":"steering","data":{"text":"adjust"}}`,
		`{"v":1,"seq":2,"ts":1765360802000,"kind":"item","turn":1,"type":"tool_call",` +
			`"data":{"tool_name":"shell","arguments_json":"{}"}}`,
		`{"v":1,"seq":3,"ts":1765360803000,"kind":"item","turn":1,"type":"tool_result",` +
			`"data":{"tool_name":"shell","preview":"secret"}}`,
		`{"v":1,"seq":4,"ts":1765360804000,"kind":"item","turn":1,"type":"interrupted",` +
			`"data":{"assistant":"partial answer"}}`,
	} {
		var record transcript.Record
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatal(err)
		}

		reader.Record(t.Context(), dec, record, i+1)
	}

	if !recognized || !slices.Equal(roles, []string{"user", transcript.ToolCallRole, "assistant"}) {
		t.Fatalf("recognized=%t roles=%v, want true [user tool-call assistant]", recognized, roles)
	}

	// Unrecognized JSONL must stay unrecognized.
	var (
		unknownConv transcript.Conversation
		unknownSeen bool
	)

	unknownDec := &transcript.Decoder{
		Conversation: &unknownConv,
		Recognized:   &unknownSeen,
	}

	var unrelated transcript.Record
	if err := json.Unmarshal([]byte(`{"unrelated":true}`), &unrelated); err != nil {
		t.Fatal(err)
	}

	reader.Record(t.Context(), unknownDec, unrelated, 1)

	if unknownSeen {
		t.Fatal("expected unrelated record to remain unrecognized")
	}
}
