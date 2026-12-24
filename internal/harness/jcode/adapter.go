package jcode

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	jcodeCommand           = "jcode"
	jcodeIntegrationSource = "jcode-hook"
	integrationVersion     = 1
)

var managedHookEvents = []string{
	"session_start",
	"turn_start",
	"post_tool",
	"turn_end",
	"session_end",
}

type jcodeHarness struct{ harness.BaseAdapter }

type hookPayload struct {
	Event     string `json:"event"      validate:"required,notblank"`
	SessionID string `json:"session_id" validate:"required,notblank"`
}

func New() jcodeHarness {
	return jcodeHarness{BaseAdapter: harness.NewBaseAdapter(harness.Definition{
		Distribution: harness.Distribution{
			Source:    harness.DistributionGitHub,
			Repo:      "1jehuang/jcode",
			Asset:     jcodeReleaseAsset(),
			Directory: "jcode",
			Install:   distributionInstall,
		},
		ExclusiveProcess: false,
		ID:               registry.Harness("jcode"),
		ProcessNames: []string{
			jcodeCommand,
			"jcode-linux-x86_64.bin",
			"jcode-linux-aarch64.bin",
			"jcode-macos-aarch64.bin",
			"jcode-macos-x86_64.bin",
		},
		Env: harness.EnvKeys{
			Config:    []string{"JCODE_HOME"},
			SessionID: []string{"JCODE_HOOK_SESSION_ID"},
			Event:     []string{"JCODE_HOOK_EVENT"},
		},
		Capabilities: harness.Capabilities{
			SessionStart: true,
			SessionEnd:   true,
			RunningIdle:  true,
		},
		LifecycleEventAttribute:   "jcode_hook_event",
		LifecycleSourceAttributes: []string{"jcode_start_source", "source", "reason"},
		IntegrationVersion:        integrationVersion,
		IntegrationSource:         jcodeIntegrationSource,
		StateAuthority:            registry.AuthorityHook,
	})}
}

func (adapter jcodeHarness) InstallPlan(binary string) (harness.InstallPlan, error) {
	base := jcodeHome()
	if base == "" {
		return harness.InstallPlan{}, harness.ErrHomeUnknown
	}

	definition := adapter.Definition()

	return harness.InstallPlan{
		Actions: []harness.InstallAction{
			harness.TOMLMergeAction{Plan: harness.TOMLMergeInstallPlan{
				Path:        filepath.Join(base, "config.toml"),
				Source:      jcodeIntegrationSource,
				Label:       "jcode hooks",
				ConfigLabel: "jcode config",
				Identity:    definition.ArtifactIdentity(),
				Merge: func(config map[string]any, isManaged func(string) bool) (bool, error) {
					return mergeHooks(config, binary, definition.ID, isManaged)
				},
				Remove:  removeHooks,
				Inspect: hasManagedHooks,
			}},
		},
	}, nil
}

func (jcodeHarness) ResumeCommand(sessionID string, _ string) []string {
	if sessionID == "" {
		return nil
	}

	return []string{jcodeCommand, harness.ResumeFlag, sessionID}
}

func (jcodeHarness) PayloadCompatible(rawPayload json.RawMessage) bool {
	return harness.PayloadValidator[hookPayload]()(rawPayload)
}

func (jcodeHarness) PayloadDefaults(payload map[string]any) (harness.PayloadDefaults, error) {
	return jcodePayloadDefaults(payload), nil
}

func (adapter jcodeHarness) HandleHook(
	_ context.Context,
	invocation harness.HookInvocation,
) (harness.HookResult, error) {
	payload, raw := resolveHookPayload(invocation)
	event := cmp.Or(
		strings.TrimSpace(invocation.Event),
		harness.PayloadString(payload, "event"),
		strings.TrimSpace(os.Getenv("JCODE_HOOK_EVENT")),
	)

	report, ok := buildHookObservation(adapter.Definition(), event, payload, raw)

	return harness.HookResult{
		Report:    report,
		HasReport: ok,
		Response:  nil,
	}, nil
}

func (jcodeHarness) ProcessSessionIdentity(
	process processinfo.Process,
) (registry.ObservationIdentity, bool) {
	sessionID := jcodeResumeSessionID(process.Args)
	if sessionID == "" {
		return registry.ObservationIdentity{}, false
	}

	return registry.ObservationIdentity{
		SessionID:   sessionID,
		SessionPath: jcodeSessionPath(sessionID),
		CWD:         process.CWD,
		Attributes:  nil,
	}, true
}

func jcodeResumeSessionID(args []string) string {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}

		if arg == harness.ResumeFlag {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return cleanSessionID(args[i+1])
			}

			return ""
		}

		if value, ok := strings.CutPrefix(arg, harness.ResumeFlag+"="); ok {
			return cleanSessionID(value)
		}
	}

	return ""
}

func cleanSessionID(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "." || trimmed == ".." ||
		strings.ContainsAny(trimmed, "/\\") || filepath.Base(trimmed) != trimmed {
		return ""
	}

	return trimmed
}

func resolveHookPayload(invocation harness.HookInvocation) (map[string]any, json.RawMessage) {
	if len(invocation.Payload) > 0 {
		return invocation.Payload, invocation.RawPayload
	}

	if envPayload := strings.TrimSpace(os.Getenv("JCODE_HOOK_PAYLOAD")); envPayload != "" {
		raw := json.RawMessage(envPayload)
		if payload, ok := harness.PayloadObject(raw); ok {
			return overlayEnvFields(payload), raw
		}
	}

	payload := overlayEnvFields(make(map[string]any))
	if len(payload) == 0 {
		return nil, invocation.RawPayload
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return payload, invocation.RawPayload
	}

	return payload, json.RawMessage(encoded)
}

func overlayEnvFields(payload map[string]any) map[string]any {
	pairs := []struct {
		key string
		env string
	}{
		{"event", "JCODE_HOOK_EVENT"},
		{"session_id", "JCODE_HOOK_SESSION_ID"},
		{"cwd", "JCODE_HOOK_CWD"},
		{"source", "JCODE_HOOK_SOURCE"},
		{"status", "JCODE_HOOK_STATUS"},
		{"model", "JCODE_HOOK_MODEL"},
		{"tool_name", "JCODE_HOOK_TOOL_NAME"},
		{"error", "JCODE_HOOK_ERROR"},
		{"reason", "JCODE_HOOK_REASON"},
	}

	for _, pair := range pairs {
		if harness.PayloadString(payload, pair.key) != "" {
			continue
		}

		if value := strings.TrimSpace(os.Getenv(pair.env)); value != "" {
			payload[pair.key] = value
		}
	}

	return payload
}

func jcodePayloadDefaults(payload map[string]any) harness.PayloadDefaults {
	sessionID := harness.PayloadString(payload, "session_id")
	cwd := harness.PayloadString(payload, "cwd")
	attributes := harness.PayloadAttributes(payload, map[string][]string{
		"jcode_hook_event":   {"event"},
		"jcode_start_source": {"source"},
		"jcode_status":       {"status"},
		"jcode_model":        {"model"},
		"jcode_tool_name":    {"tool_name"},
		"jcode_error":        {"error"},
		"jcode_reason":       {"reason"},
	})

	return harness.PayloadDefaults{
		SessionID:   sessionID,
		SessionPath: jcodeSessionPath(sessionID),
		CWD:         cwd,
		ProjectRoot: cwd,
		Event:       harness.PayloadString(payload, "event"),
		Attributes:  attributes,
	}
}

func buildHookObservation(
	definition harness.Definition,
	event string,
	payload map[string]any,
	raw json.RawMessage,
) (registry.Observation, bool) {
	claim, activity, ok := jcodeTransitionForHook(event, payload)
	if !ok {
		return registry.Observation{}, false
	}

	defaults := jcodePayloadDefaults(payload)
	if defaults.SessionID == "" {
		return registry.Observation{}, false
	}

	attributes := defaults.Attributes
	if attributes == nil {
		attributes = make(map[string]string)
	}

	harness.AddAttributeString(attributes, "jcode_hook_event", event)

	return registry.Observation{
		Harness: definition.ID,
		At:      time.Time{},
		Subject: registry.ObservationIdentity{
			SessionID:   defaults.SessionID,
			SessionPath: defaults.SessionPath,
			CWD:         defaults.CWD,
			Attributes:  attributes,
		},
		Evidence: &registry.Report{
			Lifecycle: nil,
			Reporter: registry.Reporter{
				Sequence:     nil,
				Integration:  definition.IntegrationSource,
				Version:      definition.IntegrationVersion,
				MultiSession: true,
			},
			Event:            event,
			Claim:            claim,
			Activity:         activity,
			Attributes:       attributes,
			DetailObservedAt: nil,
			Process:          nil,
			Location:         nil,
			Listing: &registry.Listing{
				ResumeCommand: []string{jcodeCommand, harness.ResumeFlag, defaults.SessionID},
				CWD:           defaults.CWD,
				ProjectRoot:   defaults.ProjectRoot,
				ProcessPID:    0,
				Current:       false,
			},
			Payload: raw,
			Detail:  nil,
		},
	}, true
}

func jcodeTransitionForHook(
	event string,
	payload map[string]any,
) (*registry.Presence, *registry.Activity, bool) {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "session_start":
		return new(registry.PresenceLive), new(registry.ActivityIdle), true
	case "turn_start", "post_tool":
		return new(registry.PresenceLive), new(registry.ActivityRunning), true
	case "turn_end":
		if strings.EqualFold(harness.PayloadString(payload, "status"), "error") {
			return new(registry.PresenceLive), new(registry.ActivityFailed), true
		}

		return new(registry.PresenceLive), new(registry.ActivityIdle), true
	case "session_end":
		return new(registry.PresenceGone), nil, true
	default:
		return nil, nil, false
	}
}

func mergeHooks(
	config map[string]any,
	binary string,
	id registry.Harness,
	isManaged func(string) bool,
) (bool, error) {
	hooksTable, err := ensureHooksTable(config)
	if err != nil {
		return false, err
	}

	changed := false

	for _, event := range managedHookEvents {
		desired := harness.NativeHookCommand(binary, id, event)

		updated, err := upsertHookCommand(hooksTable, event, desired, isManaged)
		if err != nil {
			return false, err
		}

		changed = changed || updated
	}

	for event := range hooksTable {
		if slices.Contains(managedHookEvents, event) {
			continue
		}

		if removed := removeManagedHookCommands(hooksTable, event, isManaged); removed {
			changed = true
		}
	}

	return changed, nil
}

func removeHooks(config map[string]any, isManaged func(string) bool) bool {
	hooksTable, ok := lookupHooksTable(config)
	if !ok {
		return false
	}

	changed := false

	for event := range hooksTable {
		if removeManagedHookCommands(hooksTable, event, isManaged) {
			changed = true
		}
	}

	if changed && len(hooksTable) == 0 {
		delete(config, "hooks")
	}

	return changed
}

func hasManagedHooks(config map[string]any, isManaged func(string) bool) bool {
	hooksTable, ok := lookupHooksTable(config)
	if !ok {
		return false
	}

	for _, event := range managedHookEvents {
		commands, err := decodeHookCommands(hooksTable, event)
		if err != nil {
			continue
		}

		if slices.ContainsFunc(commands, isManaged) {
			return true
		}
	}

	return false
}

func ensureHooksTable(config map[string]any) (map[string]any, error) {
	value, exists := config["hooks"]
	if !exists || value == nil {
		hooks := make(map[string]any)
		config["hooks"] = hooks

		return hooks, nil
	}

	hooks, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: hooks is not a table", harness.ErrHookConfigShape)
	}

	return hooks, nil
}

func lookupHooksTable(config map[string]any) (map[string]any, bool) {
	value, exists := config["hooks"]
	if !exists || value == nil {
		return nil, false
	}

	hooks, ok := value.(map[string]any)

	return hooks, ok
}

func upsertHookCommand(
	hooks map[string]any,
	event string,
	desired string,
	isManaged func(string) bool,
) (bool, error) {
	existing, err := decodeHookCommands(hooks, event)
	if err != nil {
		return false, err
	}

	var (
		userCommands    []string
		managedCommands []string
	)

	for _, command := range existing {
		if isManaged(command) {
			managedCommands = append(managedCommands, command)
			continue
		}

		userCommands = append(userCommands, command)
	}

	if len(managedCommands) == 1 && managedCommands[0] == desired {
		return false, nil
	}

	userCommands = append(userCommands, desired)
	if len(userCommands) == 1 {
		hooks[event] = userCommands[0]
	} else {
		hooks[event] = userCommands
	}

	return true, nil
}

func removeManagedHookCommands(
	hooks map[string]any,
	event string,
	isManaged func(string) bool,
) bool {
	existing, err := decodeHookCommands(hooks, event)
	if err != nil || len(existing) == 0 {
		return false
	}

	kept := make([]string, 0, len(existing))
	removed := false

	for _, command := range existing {
		if isManaged(command) {
			removed = true
			continue
		}

		kept = append(kept, command)
	}

	if !removed {
		return false
	}

	switch len(kept) {
	case 0:
		delete(hooks, event)
	case 1:
		hooks[event] = kept[0]
	default:
		hooks[event] = kept
	}

	return true
}

func decodeHookCommands(hooks map[string]any, event string) ([]string, error) {
	value, exists := hooks[event]
	if !exists || value == nil {
		return nil, nil
	}

	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return nil, nil
		}

		return []string{trimmed}, nil
	case []string:
		return slices.Clone(typed), nil
	case []any:
		commands := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf(
					"%w: hooks.%s contains non-string entry",
					harness.ErrHookConfigShape,
					event,
				)
			}

			if trimmed := strings.TrimSpace(text); trimmed != "" {
				commands = append(commands, trimmed)
			}
		}

		return commands, nil
	default:
		return nil, fmt.Errorf(
			"%w: hooks.%s must be a string or list of strings",
			harness.ErrHookConfigShape,
			event,
		)
	}
}

func jcodeHome() string {
	return jcodeHomeFrom(harness.HomeDir())
}

func jcodeHomeFrom(home string) string {
	if value := strings.TrimSpace(os.Getenv("JCODE_HOME")); value != "" {
		return value
	}

	if home == "" {
		return ""
	}

	return filepath.Join(home, ".jcode")
}

func jcodeSessionPath(sessionID string) string {
	cleanID := cleanSessionID(sessionID)
	if cleanID == "" {
		return ""
	}

	base := jcodeHome()
	if base == "" {
		return ""
	}

	return filepath.Join(base, "sessions", cleanID+".json")
}
