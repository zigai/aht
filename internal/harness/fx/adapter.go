package fx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	fxCommand                  = "fx"
	fxIntegrationSource        = "fx-hook"
	integrationVersion         = 1
	terminalHookTimeoutSeconds = 3
)

type fxHarness struct{ harness.BaseAdapter }

func New() fxHarness {
	return fxHarness{BaseAdapter: harness.NewBaseAdapter(harness.Definition{
		Distribution: harness.Distribution{
			Source: harness.DistributionGitHub,
			Repo:   "vercel-labs/fx",
			Asset:  fxReleaseAsset(),
			// v0.0.21 removed the fx hook CLI from stable builds:
			// https://github.com/vercel-labs/fx/releases/tag/v0.0.21
			MaxVersion: "v0.0.20",
			Directory:  "fx",
			Install:    distributionInstall,
		},
		DetailCapabilities: registry.DetailCapabilities{
			Native: registry.DetailSupport{Permission: true, Question: true, UsageLimit: false},
			Screen: registry.DetailSupport{Permission: false, Question: false, UsageLimit: false},
		},
		PayloadOmissions:     []string{"tool_input", "tool_response"},
		ExclusiveProcess:     false,
		RetainNativeActivity: true,
		ID:                   registry.Harness("fx"),
		ProcessNames:         []string{fxCommand},
		Env: harness.EnvKeys{
			Config: []string{"FX_HOME"},
		},
		Capabilities: harness.Capabilities{
			SessionStart:      true,
			SessionEnd:        true,
			RunningIdle:       true,
			WaitingPermission: true,
		},
		LifecycleEventAttribute:   "fx_hook_event",
		LifecycleSourceAttributes: []string{"fx_start_source", "source", "reason"},
		IntegrationVersion:        integrationVersion,
		IntegrationSource:         fxIntegrationSource,
		StateAuthority:            registry.AuthorityHook,
		ProgramStatusApp:          "fx",
	})}
}

func (adapter fxHarness) InstallPlan(binary string) (harness.InstallPlan, error) {
	base := fxHome()
	if base == "" {
		return harness.InstallPlan{}, harness.ErrHomeUnknown
	}

	plan := harness.JSONCommandHookInstallPlan{
		HooksKey:      "hooks",
		Path:          filepath.Join(base, "hooks.json"),
		Source:        fxIntegrationSource,
		Label:         "fx hooks",
		ConfigLabel:   "fx config",
		StatusMessage: "Recording agent session",
		Hooks: harness.CommandHookSpecs(binary, adapter.Definition(), []harness.CommandHook{
			{
				Event:      "SessionStart",
				Matcher:    "startup|resume|clear",
				Transition: harness.HookActivityIdle,
			},
			{
				Event:      "SessionStart",
				Matcher:    "compact",
				Transition: harness.HookPresenceLive,
			},
			{Event: "UserPromptSubmit", Transition: harness.HookActivityRunning},
			{Event: "PermissionRequest", Matcher: "*", Transition: harness.HookActivityWaiting},
			{Event: "PermissionDenied", Transition: harness.HookActivityIdle},
			{
				Event:      "PostToolUse",
				Transition: harness.HookActivityRunning,
				Stdin:      harness.ReportStdinDefaults,
			},
			{
				Event:      "PostToolUseFailure",
				Transition: harness.HookActivityRunning,
				Stdin:      harness.ReportStdinDefaults,
			},
			{Event: "PreCompact", Transition: harness.HookActivityRunning},
			{Event: "PostCompact", Matcher: "manual", Transition: harness.HookActivityIdle},
			{Event: "Stop", Transition: harness.HookActivityIdle},
			{Event: "StopFailure", Transition: harness.HookActivityFailed},
			{
				Event:          "Interrupt",
				Transition:     harness.HookActivityInterrupted,
				TimeoutSeconds: terminalHookTimeoutSeconds,
			},
			{
				Event:          "SessionEnd",
				Transition:     harness.HookPresenceGone,
				TimeoutSeconds: terminalHookTimeoutSeconds,
			},
		}),
	}
	plan.Trust = hookTrust{home: base, path: plan.Path, hooks: plan.Hooks}

	return harness.InstallPlan{
		Actions: []harness.InstallAction{
			harness.JSONCommandHookAction{Plan: plan},
			harness.ShimAction{},
		},
	}, nil
}

func (fxHarness) ResumeCommand(sessionID string, _ string) []string {
	if sessionID == "" {
		return nil
	}

	return []string{fxCommand, harness.ResumeFlag, sessionID}
}

func (fxHarness) PayloadCompatible(rawPayload json.RawMessage) bool {
	return harness.PayloadValidator[harness.CommandHookPayload]()(rawPayload)
}

func (fxHarness) PayloadDefaults(payload map[string]any) (harness.PayloadDefaults, error) {
	attributes := harness.PayloadAttributes(payload, map[string][]string{
		"fx_hook_event":        {"hook_event_name"},
		"fx_start_source":      {"source"},
		"fx_reason":            {"reason"},
		"fx_permission_mode":   {"permission_mode"},
		"fx_surface":           {"fx_surface"},
		"fx_tool_name":         {"tool_name"},
		"fx_agent_id":          {"agent_id"},
		"fx_notification_type": {"notification_type"},
	})
	harness.AddAttributeString(
		attributes,
		"fx_turn_id",
		harness.PayloadBoolString(payload, "fx_turn_id"),
	)

	cwd := harness.PayloadString(payload, "cwd")
	sessionID := harness.PayloadString(payload, "session_id")

	sessionPath := harness.PayloadString(payload, "transcript_path")
	if sessionPath == "" && sessionID != "" {
		sessionPath = fxSessionPath(sessionID)
	}

	return harness.PayloadDefaults{
		SessionID:   sessionID,
		SessionPath: sessionPath,
		CWD:         cwd,
		ProjectRoot: cwd,
		Event:       harness.PayloadString(payload, "hook_event_name"),
		Attributes:  attributes,
	}, nil
}

func (fxHarness) ProcessSessionIdentity(
	process processinfo.Process,
) (registry.ObservationIdentity, bool) {
	sessionID := fxResumeSessionID(process.Args)
	if sessionID == "" {
		return registry.ObservationIdentity{}, false
	}

	return registry.ObservationIdentity{
		SessionID:   sessionID,
		SessionPath: fxSessionPath(sessionID),
		CWD:         process.CWD,
		Attributes:  nil,
	}, true
}

func fxResumeSessionID(args []string) string {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}

		if arg == harness.ResumeFlag || arg == "-r" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return validResumeToken(args[i+1])
			}

			return ""
		}

		if value, ok := strings.CutPrefix(arg, harness.ResumeFlag+"="); ok {
			return validResumeToken(value)
		}

		if arg == "session" && i+2 < len(args) && args[i+1] == "resume" {
			return validResumeToken(args[i+2])
		}
	}

	return ""
}

func validResumeToken(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "." || trimmed == ".." ||
		strings.EqualFold(trimmed, "last") ||
		strings.ContainsAny(trimmed, "/\\") || filepath.Base(trimmed) != trimmed {
		return ""
	}

	return trimmed
}

func fxHome() string {
	return fxHomeFrom(harness.HomeDir())
}

func fxHomeFrom(home string) string {
	if value := strings.TrimSpace(os.Getenv("FX_HOME")); value != "" {
		return value
	}

	if home == "" {
		return ""
	}

	return filepath.Join(home, ".fx")
}

func fxSessionPath(sessionID string) string {
	cleanID := validResumeToken(sessionID)
	if cleanID == "" {
		return ""
	}

	base := fxHome()
	if base == "" {
		return ""
	}

	return filepath.Join(base, "sessions", "v2", cleanID, "log.jsonl")
}
