package jcode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/transcript"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestHandleHookTransitions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	adapter := New()

	tests := []struct {
		name         string
		event        string
		payload      map[string]any
		wantOK       bool
		wantPresence registry.Presence
		wantActivity *registry.Activity
	}{
		{
			name:  "session start",
			event: "session_start",
			payload: map[string]any{
				"event":      "session_start",
				"session_id": "ses-1",
				"cwd":        "/repo",
				"source":     "create",
			},
			wantOK:       true,
			wantPresence: registry.PresenceLive,
			wantActivity: new(registry.ActivityIdle),
		},
		{
			name:  "turn start",
			event: "turn_start",
			payload: map[string]any{
				"event":      "turn_start",
				"session_id": "ses-1",
				"cwd":        "/repo",
				"model":      "claude-sonnet-4-6",
			},
			wantOK:       true,
			wantPresence: registry.PresenceLive,
			wantActivity: new(registry.ActivityRunning),
		},
		{
			name:  "post tool",
			event: "post_tool",
			payload: map[string]any{
				"event":      "post_tool",
				"session_id": "ses-1",
				"cwd":        "/repo",
				"tool_name":  "bash",
			},
			wantOK:       true,
			wantPresence: registry.PresenceLive,
			wantActivity: new(registry.ActivityRunning),
		},
		{
			name:  "turn end ok",
			event: "turn_end",
			payload: map[string]any{
				"event":      "turn_end",
				"session_id": "ses-1",
				"cwd":        "/repo",
				"status":     "ok",
			},
			wantOK:       true,
			wantPresence: registry.PresenceLive,
			wantActivity: new(registry.ActivityIdle),
		},
		{
			name:  "turn end error",
			event: "turn_end",
			payload: map[string]any{
				"event":      "turn_end",
				"session_id": "ses-1",
				"cwd":        "/repo",
				"status":     "error",
				"error":      "provider timeout",
			},
			wantOK:       true,
			wantPresence: registry.PresenceLive,
			wantActivity: new(registry.ActivityFailed),
		},
		{
			name:  "session end",
			event: "session_end",
			payload: map[string]any{
				"event":      "session_end",
				"session_id": "ses-1",
				"cwd":        "/repo",
			},
			wantOK:       true,
			wantPresence: registry.PresenceGone,
			wantActivity: nil,
		},
		{
			name:  "unknown event ignored",
			event: "pre_tool_transform",
			payload: map[string]any{
				"event":      "pre_tool_transform",
				"session_id": "ses-1",
			},
			wantOK: false,
		},
		{
			name:  "missing session id ignored",
			event: "turn_start",
			payload: map[string]any{
				"event": "turn_start",
			},
			wantOK: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(test.payload)
			if err != nil {
				t.Fatal(err)
			}

			result, err := adapter.HandleHook(t.Context(), harness.HookInvocation{
				Event:      test.event,
				RawPayload: raw,
				Payload:    test.payload,
			})
			if err != nil {
				t.Fatalf("HandleHook returned error: %v", err)
			}

			if result.HasReport != test.wantOK {
				t.Fatalf("HasReport = %t, want %t", result.HasReport, test.wantOK)
			}

			if !test.wantOK {
				return
			}

			report, ok := result.Report.Evidence.(*registry.Report)
			if !ok {
				t.Fatalf("unexpected evidence type %T", result.Report.Evidence)
			}

			if report.Claim == nil || *report.Claim != test.wantPresence {
				t.Fatalf("Claim = %v, want %s", report.Claim, test.wantPresence)
			}

			if test.wantActivity == nil {
				if report.Activity != nil {
					t.Fatalf("Activity = %s, want nil", *report.Activity)
				}
			} else if report.Activity == nil || *report.Activity != *test.wantActivity {
				t.Fatalf("Activity = %v, want %s", report.Activity, *test.wantActivity)
			}

			wantPath := filepath.Join(home, "sessions", "ses-1.json")
			if result.Report.Subject.SessionPath != wantPath {
				t.Fatalf("SessionPath = %q, want %q", result.Report.Subject.SessionPath, wantPath)
			}
		})
	}
}

func TestHandleHookReadsEnvPayload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)
	t.Setenv("JCODE_HOOK_EVENT", "session_start")
	t.Setenv("JCODE_HOOK_SESSION_ID", "ses-env")
	t.Setenv("JCODE_HOOK_CWD", "/workspace")
	t.Setenv("JCODE_HOOK_SOURCE", "resume")
	t.Setenv(
		"JCODE_HOOK_PAYLOAD",
		`{"event":"session_start","session_id":"ses-env",`+
			`"cwd":"/workspace","source":"resume"}`,
	)

	adapter := New()

	result, err := adapter.HandleHook(t.Context(), harness.HookInvocation{
		Event: "session_start",
	})
	if err != nil {
		t.Fatalf("HandleHook returned error: %v", err)
	}

	if !result.HasReport {
		t.Fatal("expected HasReport")
	}

	if result.Report.Subject.SessionID != "ses-env" {
		t.Fatalf("SessionID = %q, want %q", result.Report.Subject.SessionID, "ses-env")
	}

	lifecycle := adapter.LifecycleDefaults("session_start", result.Report.Subject.Attributes)
	if lifecycle.Lifecycle != registry.NativeLifecycleResume {
		t.Fatalf("Lifecycle = %q, want %q", lifecycle.Lifecycle, registry.NativeLifecycleResume)
	}
}

func TestPayloadCompatibility(t *testing.T) {
	t.Parallel()

	adapter := New()
	if !adapter.PayloadCompatible(
		json.RawMessage(`{"event":"turn_end","session_id":"ses-1","status":"ok"}`),
	) {
		t.Fatal("expected valid jcode hook payload to be compatible")
	}

	if adapter.PayloadCompatible(json.RawMessage(`{"session_id":"ses-1"}`)) {
		t.Fatal("expected payload without event to be rejected")
	}
}

func TestProcessSessionIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	adapter := New()

	tests := []struct {
		name   string
		args   []string
		wantOK bool
		wantID string
	}{
		{
			name:   "resume flag value",
			args:   []string{"jcode", "--resume", "ses-abc"},
			wantOK: true,
			wantID: "ses-abc",
		},
		{
			name:   "resume equals form",
			args:   []string{"jcode", "--resume=ses-def"},
			wantOK: true,
			wantID: "ses-def",
		},
		{
			name:   "bare resume lists sessions",
			args:   []string{"jcode", "--resume"},
			wantOK: false,
		},
		{
			name:   "resume after double dash ignored",
			args:   []string{"jcode", "--", "--resume", "ses-ignored"},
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
		})
	}
}

func TestTranscriptAndTitles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	sessionPath := filepath.Join(home, "sessions", "ses-hist.json")
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o700); err != nil {
		t.Fatal(err)
	}

	rawSession := `{
		"id": "ses-hist",
		"parent_id": "ses-parent",
		"title": "Auto title",
		"custom_title": "Fix cache invalidation",
		"model": "claude-sonnet-4-6",
		"working_dir": "/repo/app",
		"created_at": "2026-12-10T10:00:00Z",
		"updated_at": "2026-12-10T10:05:00Z",
		"messages": [
			{
				"id": "m1",
				"role": "user",
				"display_role": "system",
				"content": [{"type": "text", "text": "internal notice"}],
				"timestamp": "2026-12-10T10:00:01Z"
			},
			{
				"id": "m2",
				"role": "user",
				"content": [{"type": "text", "text": "Inspect cache invalidation"}],
				"timestamp": "2026-12-10T10:00:02Z"
			},
			{
				"id": "m3",
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Running tests now."},
					{"type": "tool_use", "id": "t1", "name": "bash", "input": {"command": "go test ./..."}}
				],
				"timestamp": "2026-12-10T10:01:00Z"
			}
		]
	}`
	if err := os.WriteFile(sessionPath, []byte(rawSession), 0o600); err != nil {
		t.Fatal(err)
	}

	adapter := New()

	titles, err := adapter.SessionTitles(t.Context(), []registry.ObservationIdentity{
		{SessionID: "ses-hist"},
	})
	if err != nil {
		t.Fatalf("SessionTitles error: %v", err)
	}

	if !slices.Equal(titles, []string{"Fix cache invalidation"}) {
		t.Fatalf("SessionTitles = %v, want [Fix cache invalidation]", titles)
	}

	var (
		conv       transcript.Conversation
		recognized bool
		roles      []string
		texts      []string
	)

	dec := &transcript.Decoder{
		Conversation: &conv,
		Recognized:   &recognized,
		IncludeTools: true,
		Emit: func(_ context.Context, role string, body string, _ string, _ int, _ time.Time) {
			roles = append(roles, role)
			texts = append(texts, body)
		},
	}

	reader := adapter.Transcript()
	if err := reader.Document(t.Context(), dec, []byte(rawSession)); err != nil {
		t.Fatalf("Document error: %v", err)
	}

	if !recognized {
		t.Fatal("expected transcript to be recognized")
	}

	if conv.SessionID != "ses-hist" || conv.ParentSessionID != "ses-parent" ||
		conv.CWD != "/repo/app" {
		t.Fatalf("unexpected conversation metadata: %+v", conv)
	}

	if conv.CustomTitle != "Fix cache invalidation" || conv.Title != "Auto title" {
		t.Fatalf("unexpected titles: %+v", conv)
	}

	if !slices.Equal(roles, []string{"user", "assistant", transcript.ToolCallRole}) {
		t.Fatalf("emitted roles = %v, want [user assistant tool-call]", roles)
	}

	if texts[0] != "Inspect cache invalidation" {
		t.Fatalf("first message = %q", texts[0])
	}
}

func TestSessionPathRejectsPathTraversal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	for _, bad := range []string{"", ".", "..", "../escape", "a/b", `a\b`} {
		if got := jcodeSessionPath(bad); got != "" {
			t.Fatalf("jcodeSessionPath(%q) = %q, want empty", bad, got)
		}
	}

	want := filepath.Join(home, "sessions", "ses-ok.json")
	if got := jcodeSessionPath("ses-ok"); got != want {
		t.Fatalf("jcodeSessionPath(ses-ok) = %q, want %q", got, want)
	}
}

func TestLocationsFollowEnvironmentOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	adapter := New()

	globalOnly := adapter.Locations("")
	hasGlobalConfig := false

	for _, loc := range globalOnly {
		if loc.Path == filepath.Join(home, "config.toml") {
			hasGlobalConfig = true
		}

		if loc.Scope == "project" {
			t.Fatalf("unexpected project location with empty projectDir: %+v", loc)
		}
	}

	if !hasGlobalConfig {
		t.Fatalf(
			"expected %s in global locations: %+v",
			filepath.Join(home, "config.toml"),
			globalOnly,
		)
	}

	projectDir := filepath.Join(home, "repo")
	withProject := adapter.Locations(projectDir)

	hasProjectSkills := false

	for _, loc := range withProject {
		if loc.Path == filepath.Join(projectDir, ".jcode", "skills") {
			hasProjectSkills = true
		}
	}

	if !hasProjectSkills {
		t.Fatalf("expected project .jcode/skills in locations: %+v", withProject)
	}
}

func TestTranscriptEdgeCasesAndErrorPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)

	adapter := New()
	reader := adapter.Transcript()

	// Invalid JSON returns ErrInvalidRecord.
	var (
		conv       transcript.Conversation
		recognized bool
	)

	dec := &transcript.Decoder{Conversation: &conv, Recognized: &recognized}
	if err := reader.Document(
		t.Context(),
		dec,
		[]byte(`{bad`),
	); !errors.Is(
		err,
		transcript.ErrInvalidRecord,
	) {
		t.Fatalf("invalid JSON err = %v, want ErrInvalidRecord", err)
	}

	// Missing session id returns ErrUnknownFormat.
	if err := reader.Document(t.Context(), dec, []byte(`{"title":"no id"}`)); !errors.Is(
		err,
		transcript.ErrUnknownFormat,
	) {
		t.Fatalf("missing id err = %v, want ErrUnknownFormat", err)
	}

	// env_snapshot.working_dir fallback and background_task/file_activity filtering.
	doc := `{
		"id": "ses-fallback",
		"title": "Plain title",
		"env_snapshot": {"working_dir": "/repo/env-fallback"},
		"messages": [
			{"id":"m1","role":"user","display_role":"background_task","content":"bg"},
			{"id":"m2","role":"user","display_role":"file_activity","content":"fa"},
			{"id":"m3","role":"user","content":"kept"}
		]
	}`

	var bodies []string

	dec = &transcript.Decoder{
		Conversation: &conv,
		Recognized:   &recognized,
		Emit: func(_ context.Context, _ string, body string, _ string, _ int, _ time.Time) {
			bodies = append(bodies, body)
		},
	}
	if err := reader.Document(t.Context(), dec, []byte(doc)); err != nil {
		t.Fatalf("Document error: %v", err)
	}

	if conv.CWD != "/repo/env-fallback" || !slices.Equal(bodies, []string{"kept"}) {
		t.Fatalf("cwd=%q bodies=%v", conv.CWD, bodies)
	}

	// SessionTitles falls back to plain title when custom_title is empty, and
	// ignores traversal IDs.
	sessionPath := filepath.Join(home, "sessions", "ses-fallback.json")
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(sessionPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	titles, err := adapter.SessionTitles(t.Context(), []registry.ObservationIdentity{
		{SessionID: "ses-fallback"},
		{SessionID: "../escape"},
	})
	if err != nil {
		t.Fatalf("SessionTitles error: %v", err)
	}

	if !slices.Equal(titles, []string{"Plain title", ""}) {
		t.Fatalf("SessionTitles = %v", titles)
	}
}
