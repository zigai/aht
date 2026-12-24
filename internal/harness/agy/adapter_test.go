package agy_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/agy"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/internal/testharness"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestPayloadDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name       string
		harness    registry.Harness
		payload    string
		wantID     string
		wantPath   string
		wantCWD    string
		wantRoot   string
		wantEvent  string
		wantAttr   string
		wantAttrKV string
	}{
		{
			name:    "agy",
			harness: registry.Harness("agy"),
			payload: `{"conversationId":"agy-session","transcriptPath":"/repo/` +
				`.gemini/antigravity/transcript.jsonl","workspacePaths":["/` +
				`repo"],"event":"PreToolUse","toolCall":{"name":"run_command"` +
				`,"args":{"Cwd":"/repo/subdir"}}}`,
			wantID:     "agy-session",
			wantPath:   "/repo/.gemini/antigravity/transcript.jsonl",
			wantCWD:    "/repo/subdir",
			wantRoot:   "/repo",
			wantEvent:  "PreToolUse",
			wantAttr:   "agy_tool_name",
			wantAttrKV: "run_command",
		},
		{
			name:    "agy prefers top-level cwd",
			harness: registry.Harness("agy"),
			payload: `{"conversationId":"agy-session","transcriptPath":"/repo/` +
				`.gemini/antigravity/transcript.jsonl","cwd":"/repo/work",` +
				`"workspacePaths":["/repo"],"hookEventName":"PreToolUse",` +
				`"toolCall":{"name":"run_command","args":{"Cwd":"/repo/subdir"}}}`,
			wantID:     "agy-session",
			wantPath:   "/repo/.gemini/antigravity/transcript.jsonl",
			wantCWD:    "/repo/work",
			wantRoot:   "/repo",
			wantEvent:  "PreToolUse",
			wantAttr:   "agy_hook_event",
			wantAttrKV: "PreToolUse",
		},
		{
			name:    "agy falls back to workspace path",
			harness: registry.Harness("agy"),
			payload: `{"conversationId":"agy-session","transcriptPath":"/repo/` +
				`.gemini/antigravity/transcript.jsonl","workspacePaths":["/` +
				`repo"],"hookEventName":"SessionStart"}`,
			wantID:     "agy-session",
			wantPath:   "/repo/.gemini/antigravity/transcript.jsonl",
			wantCWD:    "/repo",
			wantRoot:   "/repo",
			wantEvent:  "SessionStart",
			wantAttr:   "agy_hook_event",
			wantAttrKV: "SessionStart",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := adapters.PayloadDefaults(test.harness, json.RawMessage(test.payload))
			if err != nil {
				t.Fatalf("unexpected error from PayloadDefaults: %v", err)
			}

			if got.SessionID != test.wantID ||
				got.SessionPath != test.wantPath ||
				got.CWD != test.wantCWD ||
				got.ProjectRoot != test.wantRoot ||
				got.Event != test.wantEvent {
				t.Fatalf("unexpected defaults: %#v", got)
			}

			if got.Attributes[test.wantAttr] != test.wantAttrKV {
				t.Fatalf(
					"expected attribute %s=%q, got %#v",
					test.wantAttr,
					test.wantAttrKV,
					got.Attributes,
				)
			}
		})
	}
}

func TestPayloadCompatible(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		harness registry.Harness
		payload string
		want    bool
	}{
		{
			name:    "agy accepts native hook payload",
			harness: registry.Harness("agy"),
			payload: `{"conversationId":"agy-session","workspacePaths":["/repo"],"event":"Stop"}`,
			want:    true,
		},
		{
			name:    "agy accepts snake case hook payload",
			harness: registry.Harness("agy"),
			payload: `{"conversation_id":"agy-session","workspace_paths":["/repo"],"event":"Stop"}`,
			want:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := adapters.PayloadCompatible(test.harness, json.RawMessage(test.payload))
			if got != test.want {
				t.Fatalf("expected %t, got %t", test.want, got)
			}
		})
	}
}

type agyHookTestCase struct {
	name          string
	event         string
	payload       map[string]any
	parentArgs    []string
	wantReport    bool
	wantActivity  registry.Activity
	wantLifecycle *registry.NativeLifecycle
	wantResponse  map[string]any
}

func TestHandleHookAgy(t *testing.T) {
	t.Parallel()

	tests := []agyHookTestCase{
		{
			name:  "session start reports idle with start lifecycle",
			event: "SessionStart",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"cwd":            "/repo/work",
				"workspacePaths": []any{"/repo"},
			},
			parentArgs:    nil,
			wantReport:    true,
			wantActivity:  registry.ActivityIdle,
			wantLifecycle: new(registry.NativeLifecycleStart),
			wantResponse:  map[string]any{},
		},
		{
			name:  "pre invocation reports running",
			event: "PreInvocation",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths": []any{"/repo"},
				"invocationNum":  float64(3),
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityRunning,
			wantResponse: map[string]any{},
		},
		{
			name:  "pre tool use permission reports waiting",
			event: "PreToolUse",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths": []any{"/repo"},
				"toolCall": map[string]any{
					"name": "ask_permission",
					"args": map[string]any{"Cwd": "/repo/pkg"},
				},
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityWaiting,
			wantResponse: map[string]any{"decision": "allow"},
		},
		{
			name:  "fully idle stop reports idle",
			event: "Stop",
			payload: map[string]any{
				"conversationId":    "agy-session",
				"transcriptPath":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths":    []any{"/repo"},
				"terminationReason": "model_stop",
				"fullyIdle":         true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityIdle,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop remains idle regardless of parent args",
			event: "Stop",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths": []any{"/repo"},
				"fullyIdle":      true,
			},
			parentArgs:   []string{"agy", "--print", "hello"},
			wantReport:   true,
			wantActivity: registry.ActivityIdle,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop with error termination reason reports failed",
			event: "Stop",
			payload: map[string]any{
				"conversationId":    "agy-session",
				"transcriptPath":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths":    []any{"/repo"},
				"terminationReason": "ERROR",
				"fullyIdle":         true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityFailed,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop with error string reports failed",
			event: "Stop",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths": []any{"/repo"},
				"error":          "provider failed",
				"fullyIdle":      true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityFailed,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop with snake case error reason reports failed",
			event: "Stop",
			payload: map[string]any{
				"conversation_id":    "agy-session",
				"transcript_path":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspace_paths":    []any{"/repo"},
				"termination_reason": "error",
				"fully_idle":         true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityFailed,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop with user canceled reports interrupted",
			event: "Stop",
			payload: map[string]any{
				"conversationId":    "agy-session",
				"transcriptPath":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths":    []any{"/repo"},
				"terminationReason": "USER_CANCELED",
				"fullyIdle":         true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityInterrupted,
			wantResponse: map[string]any{},
		},
		{
			name:  "fully idle stop with user cancelled reports interrupted",
			event: "Stop",
			payload: map[string]any{
				"conversationId":    "agy-session",
				"transcriptPath":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths":    []any{"/repo"},
				"terminationReason": "user_cancelled",
				"fullyIdle":         true,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityInterrupted,
			wantResponse: map[string]any{},
		},
		{
			name:  "non-idle stop stays running even with error reason",
			event: "Stop",
			payload: map[string]any{
				"conversationId":    "agy-session",
				"transcriptPath":    "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths":    []any{"/repo"},
				"terminationReason": "ERROR",
				"fullyIdle":         false,
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityRunning,
			wantResponse: map[string]any{},
		},
		{
			name:  "empty post tool use does not report",
			event: "PostToolUse",
			payload: map[string]any{
				"conversationId": "agy-session",
				"transcriptPath": "/repo/.gemini/antigravity/transcript.jsonl",
				"workspacePaths": []any{"/repo"},
				"toolCall":       nil,
			},
			parentArgs:   nil,
			wantReport:   false,
			wantActivity: "",
			wantResponse: map[string]any{},
		},
		{
			name:  "subagent pre invocation does not report",
			event: "PreInvocation",
			payload: map[string]any{
				"conversationId":     "subagent-session",
				"rootConversationId": "root-session",
				"transcriptPath":     "/repo/.gemini/antigravity/subagent.jsonl",
				"workspacePaths":     []any{"/repo"},
			},
			parentArgs:   nil,
			wantReport:   false,
			wantActivity: "",
			wantResponse: map[string]any{},
		},
		{
			name:  "subagent pre tool use still allows tool without reporting",
			event: "PreToolUse",
			payload: map[string]any{
				"conversationId":     "subagent-session",
				"rootConversationId": "root-session",
				"transcriptPath":     "/repo/.gemini/antigravity/subagent.jsonl",
				"workspacePaths":     []any{"/repo"},
				"toolCall": map[string]any{
					"name": "run_command",
					"args": map[string]any{"Cwd": "/repo"},
				},
			},
			parentArgs:   nil,
			wantReport:   false,
			wantActivity: "",
			wantResponse: map[string]any{"decision": "allow"},
		},
		{
			name:  "subagent fully idle stop does not report",
			event: "Stop",
			payload: map[string]any{
				"conversation_id":      "subagent-session",
				"root_conversation_id": "root-session",
				"transcript_path":      "/repo/.gemini/antigravity/subagent.jsonl",
				"workspace_paths":      []any{"/repo"},
				"termination_reason":   "NO_TOOL_CALL",
				"fully_idle":           true,
			},
			parentArgs:   nil,
			wantReport:   false,
			wantActivity: "",
			wantResponse: map[string]any{},
		},
		{
			name:  "root conversation matching rootConversationId still reports",
			event: "PreInvocation",
			payload: map[string]any{
				"conversationId":     "root-session",
				"rootConversationId": "root-session",
				"transcriptPath":     "/repo/.gemini/antigravity/root.jsonl",
				"workspacePaths":     []any{"/repo"},
			},
			parentArgs:   nil,
			wantReport:   true,
			wantActivity: registry.ActivityRunning,
			wantResponse: map[string]any{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assertAgyHookResult(t, test)
		})
	}
}

func assertAgyHookResult(t *testing.T, test agyHookTestCase) {
	t.Helper()

	result, ok, err := adapters.HandleHook(
		t.Context(),
		registry.Harness("agy"),
		test.event,
		json.RawMessage(`{"test":true}`),
		test.payload,
		test.parentArgs,
	)
	if !ok {
		t.Fatal("expected agy hook adapter")
	}

	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(result.Response, test.wantResponse) {
		t.Fatalf("expected response %#v, got %#v", test.wantResponse, result.Response)
	}

	if result.HasReport != test.wantReport {
		t.Fatalf("expected report ok %v, got %v", test.wantReport, result.HasReport)
	}

	if result.HasReport {
		if result.Report.ActivityClaim() == nil {
			t.Fatal("expected activity")
		}

		if *result.Report.ActivityClaim() != test.wantActivity {
			t.Fatalf(
				"expected activity %q, got %q",
				test.wantActivity,
				*result.Report.ActivityClaim(),
			)
		}

		report := result.Report.Report()
		if report == nil || report.Claim == nil || *report.Claim != registry.PresenceLive {
			t.Fatalf("expected live presence claim, got %#v", report)
		}

		if !reflect.DeepEqual(report.Lifecycle, test.wantLifecycle) {
			t.Fatalf("expected lifecycle %#v, got %#v", test.wantLifecycle, report.Lifecycle)
		}
	}
}

func TestAgySettingsUseApplicationDirectory(t *testing.T) {
	home := testharness.Isolate(t, adapters.All()...)

	locations, ok := adapters.LocationsFor(registry.Harness("agy"), "")
	if !ok {
		t.Fatal("missing locations")
	}

	want := []string{filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")}
	if got := testharness.GlobalLocationPaths(
		locations,
		harness.LocationKindConfig,
	); !slices.Equal(
		got,
		want,
	) {
		t.Fatalf("settings locations = %v, want %v", got, want)
	}
}

func TestNativeDetailsUseExplicitPromptSignals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		harness    registry.Harness
		event      string
		activity   registry.Activity
		attributes map[string]string
		want       *registry.ActivityDetail
	}{
		{
			"agy",
			"PreToolUse",
			registry.ActivityWaiting,
			map[string]string{
				"agy_tool_name": "ask_question",
			},
			new(
				registry.ActivityDetailQuestion,
			),
		},
		{
			"agy",
			"PreToolUse",
			registry.ActivityWaiting,
			map[string]string{
				"agy_tool_name": "ask_permission",
			},
			new(
				registry.ActivityDetailPermission,
			),
		},
	} {
		t.Run(string(test.harness)+"/"+test.event+string(test.activity), func(t *testing.T) {
			t.Parallel()

			report := &registry.Report{
				Event:      test.event,
				Activity:   &test.activity,
				Attributes: test.attributes,
			}

			observation := adapters.PrepareObservation(
				registry.Observation{Harness: test.harness, Evidence: report},
			)
			if !reflect.DeepEqual(observation.Report().Detail, test.want) {
				t.Fatalf("detail = %v, want %v", observation.Report().Detail, test.want)
			}
		})
	}
}

func TestAgyDefinitionAndHookConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	adapter := agy.New()
	definition := adapter.Definition()

	if definition.ProgramStatusApp != "antigravity" {
		t.Fatalf("ProgramStatusApp = %q, want %q", definition.ProgramStatusApp, "antigravity")
	}

	if !slices.Equal(definition.PayloadOmissions, []string{"lastUserInput"}) {
		t.Fatalf("PayloadOmissions = %v, want [lastUserInput]", definition.PayloadOmissions)
	}

	if !definition.Capabilities.SessionStart {
		t.Fatal("expected Capabilities.SessionStart to be true")
	}

	plan, err := adapter.InstallPlan("/usr/local/bin/aht")
	if err != nil {
		t.Fatalf("InstallPlan error: %v", err)
	}

	pluginAction, ok := plan.Actions[0].(harness.PluginDirectoryAction)
	if !ok {
		t.Fatalf("expected PluginDirectoryAction, got %T", plan.Actions[0])
	}

	var hooksConfig map[string]any

	for _, file := range pluginAction.Plan.Files {
		if file.Name == "hooks.json" {
			hooksConfig, _ = file.JSONContent.(map[string]any)
			break
		}
	}

	pluginHooks, ok := hooksConfig["aht-state"].(map[string]any)
	if !ok {
		t.Fatalf("missing aht-state hooks map: %#v", hooksConfig)
	}

	sessionStart, ok := pluginHooks["SessionStart"].([]any)
	if !ok || len(sessionStart) != 1 {
		t.Fatalf("expected single SessionStart handler, got %#v", pluginHooks["SessionStart"])
	}

	entry, ok := sessionStart[0].(map[string]any)
	if !ok {
		t.Fatalf("expected SessionStart handler object, got %T", sessionStart[0])
	}

	wantCmd := harness.NativeHookCommand("/usr/local/bin/aht", definition.ID, "SessionStart")
	if entry["type"] != harness.HookTypeCommand || entry["command"] != wantCmd {
		t.Fatalf("unexpected SessionStart handler: %#v", entry)
	}
}

func TestHandledHookEventsAreInstalled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	adapter := agy.New()

	plan, err := adapter.InstallPlan("aht")
	if err != nil {
		t.Fatalf("InstallPlan: %v", err)
	}

	var hooksConfig map[string]any

	for _, action := range plan.Actions {
		pluginAction, ok := action.(harness.PluginDirectoryAction)
		if !ok {
			continue
		}

		for _, file := range pluginAction.Plan.Files {
			if file.Name == "hooks.json" {
				hooksConfig, _ = file.JSONContent.(map[string]any)
				break
			}
		}
	}

	pluginHooks, ok := hooksConfig["aht-state"].(map[string]any)
	if !ok {
		t.Fatalf("missing aht-state hooks map in hooks.json: %#v", hooksConfig)
	}

	installed := make([]string, 0, len(pluginHooks))
	for event := range pluginHooks {
		installed = append(installed, event)
	}

	slices.Sort(installed)

	wantEvents := []string{
		"PostInvocation",
		"PostToolUse",
		"PreInvocation",
		"PreToolUse",
		"SessionStart",
		"Stop",
	}
	if !slices.Equal(installed, wantEvents) {
		t.Fatalf("installed hook events = %v, want %v", installed, wantEvents)
	}

	payload := map[string]any{
		"conversationId": "agy-session",
		"workspacePaths": []any{"/repo"},
		"toolCall":       map[string]any{"name": "run_command"},
		"fullyIdle":      true,
	}

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	for _, event := range installed {
		result, handleErr := adapter.HandleHook(t.Context(), harness.HookInvocation{
			Event:      event,
			RawPayload: rawPayload,
			Payload:    payload,
		})
		if handleErr != nil {
			t.Fatalf("HandleHook(%q) error: %v", event, handleErr)
		}

		if !result.HasReport || result.Report.Report() == nil ||
			result.Report.ActivityClaim() == nil {
			t.Fatalf(
				"HandleHook(%q) did not produce a valid report: HasReport=%t report=%#v",
				event,
				result.HasReport,
				result.Report,
			)
		}
	}

	unhandled, err := adapter.HandleHook(t.Context(), harness.HookInvocation{
		Event:      "UnregisteredHookEvent",
		RawPayload: rawPayload,
		Payload:    payload,
	})
	if err != nil {
		t.Fatalf("HandleHook(unregistered) error: %v", err)
	}

	if unhandled.HasReport {
		t.Fatalf("HandleHook(unregistered) unexpectedly reported: %#v", unhandled.Report)
	}
}

func TestProcessSessionIdentity(t *testing.T) {
	t.Parallel()

	adapter := agy.New()

	tests := []struct {
		name   string
		args   []string
		cwd    string
		wantID string
		wantOK bool
	}{
		{
			name: "space-separated conversation flag",
			args: []string{
				"/home/user/.local/bin/agy",
				"--conversation",
				"a7274e37-e79f-4b26-bf85-3a9c86c19e21",
			},
			cwd:    "/repo",
			wantID: "a7274e37-e79f-4b26-bf85-3a9c86c19e21",
			wantOK: true,
		},
		{
			name:   "assigned conversation flag",
			args:   []string{"agy", "--conversation=10e97d2d-7e31-41ae-9d6c-1298449a0a2f"},
			cwd:    "/repo",
			wantID: "10e97d2d-7e31-41ae-9d6c-1298449a0a2f",
			wantOK: true,
		},
		{
			name:   "resume and short alias last flag wins",
			args:   []string{"agy", "--resume", "first-id", "-r", "second-id"},
			cwd:    "/repo",
			wantID: "second-id",
			wantOK: true,
		},
		{
			name:   "stops at double dash",
			args:   []string{"agy", "--", "--conversation", "ignored"},
			cwd:    "/repo",
			wantID: "",
			wantOK: false,
		},
		{
			name:   "missing flag value before next flag",
			args:   []string{"agy", "--conversation", "--model", "gemini"},
			cwd:    "/repo",
			wantID: "",
			wantOK: false,
		},
		{
			name:   "bare agy has no session id",
			args:   []string{"agy"},
			cwd:    "/repo",
			wantID: "",
			wantOK: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, ok := adapter.ProcessSessionIdentity(processinfo.Process{
				Executable: "/home/user/.local/bin/agy",
				Args:       test.args,
				CWD:        test.cwd,
			})
			if ok != test.wantOK {
				t.Fatalf(
					"ProcessSessionIdentity(%v) ok = %t, want %t (got %#v)",
					test.args,
					ok,
					test.wantOK,
					got,
				)
			}

			if got.SessionID != test.wantID {
				t.Fatalf(
					"ProcessSessionIdentity(%v).SessionID = %q, want %q",
					test.args,
					got.SessionID,
					test.wantID,
				)
			}

			if ok && got.CWD != test.cwd {
				t.Fatalf(
					"ProcessSessionIdentity(%v).CWD = %q, want %q",
					test.args,
					got.CWD,
					test.cwd,
				)
			}
		})
	}
}

func TestAgyRetainsInterruptedAndHeldTurnAgainstTerminalIdle(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)
	process := registry.ProcessIdentity{
		PID:           512,
		StartIdentity: "boot:512",
		Executable:    "/usr/local/bin/agy",
	}
	def := agy.New().Definition()

	hookObs := func(at time.Time, event string, activity registry.Activity) registry.Observation {
		return registry.Observation{
			Harness: def.ID,
			At:      at,
			Subject: registry.ObservationIdentity{SessionID: "agy-root"},
			Evidence: &registry.Report{
				Reporter: registry.Reporter{Integration: def.IntegrationSource},
				Event:    event,
				Claim:    new(registry.PresenceLive),
				Activity: new(activity),
				Process:  &process,
			},
		}
	}
	terminalObs := func(at time.Time, activity registry.Activity) registry.Observation {
		return registry.Observation{
			Harness: def.ID,
			At:      at,
			Evidence: (*registry.Reading)(&registry.ScreenObservation{
				Activity:   activity,
				Authority:  registry.AuthorityTerminal,
				Reason:     "program_status",
				Process:    process,
				ObservedAt: at,
			}),
		}
	}

	for _, test := range []struct {
		name      string
		stopState registry.Activity
		wantSince time.Time
	}{
		{
			name:      "interrupted stop survives lease expiry",
			stopState: registry.ActivityInterrupted,
			wantSince: base.Add(2 * time.Second),
		},
		{
			name:      "held running stop survives resting terminal past lease",
			stopState: registry.ActivityRunning,
			wantSince: base,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			reducer := registry.NewReducer(adapters.Rules{})
			late := base.Add(2*time.Second + registry.IntegrationActivityLease + time.Minute)
			observations := []registry.Observation{
				terminalObs(base, registry.ActivityRunning),
				hookObs(base.Add(time.Second), "Stop", test.stopState),
				terminalObs(base.Add(2*time.Second), registry.ActivityIdle),
				terminalObs(late, registry.ActivityIdle),
			}

			state := registry.State{}

			for _, observation := range observations {
				var err error

				state, _, err = reducer.Apply(
					state,
					[]registry.Observation{observation},
					observation.At,
				)
				if err != nil {
					t.Fatal(err)
				}
			}

			if len(state.Sessions) != 1 {
				t.Fatalf("session count = %d, want 1", len(state.Sessions))
			}

			for _, session := range state.Sessions {
				if session.Activity() == nil || *session.Activity() != test.stopState {
					t.Fatalf("activity = %v, want %s", session.Activity(), test.stopState)
				}

				if session.Decision() == nil ||
					session.Decision().Authority != registry.AuthorityHook {
					t.Fatalf("decision = %#v, want hook authority", session.Decision())
				}

				if !session.ActivityChangedAt.Equal(test.wantSince) {
					t.Fatalf(
						"ActivityChangedAt = %s, want %s",
						session.ActivityChangedAt,
						test.wantSince,
					)
				}
			}
		})
	}
}
