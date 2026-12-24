package install

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/shlex"
	"github.com/pelletier/go-toml/v2"

	"github.com/zigai/aht/v2/internal/harness/adapters"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/pkg/registry"
)

func installHarnessAdapter(ctx context.Context, opts Options) (Result, error) {
	plan, advisor, err := installPlanForHarness(opts.Harness, opts.Binary)
	if err != nil {
		return Result{}, err
	}

	if opts.UseShim {
		if !installPlanHasShim(plan) {
			return Result{}, fmt.Errorf("%w: %q", errShimUnsupported, opts.Harness)
		}

		return newManagedShim(opts.Harness).install(opts)
	}

	result, err := runNativeActions(ctx, opts, plan, func(handler actionHandler) (Result, error) {
		return handler.install(ctx, opts, opts.Harness)
	})
	if err == nil && advisor != nil {
		result.NextStep = advisor.InstallNextStep(result.Changed, opts.DryRun)
	}

	return result, err
}

func installPlanHasShim(plan harness.InstallPlan) bool {
	for _, action := range plan.Actions {
		if _, ok := action.(harness.ShimAction); ok {
			return true
		}
	}

	return false
}

func installTrustedJSONCommandHooks(
	ctx context.Context,
	opts Options,
	harnessID registry.Harness,
	plan harness.JSONCommandHookInstallPlan,
) (Result, error) {
	result, err := installJSONCommandHooks(opts, harnessID, plan)
	if err != nil || opts.DryRun || plan.Trust == nil {
		return result, err
	}

	if err := plan.Trust.Install(ctx); err != nil {
		return result, fmt.Errorf(
			"trusting installed %s hooks: %w; fix the harness CLI and rerun aht manage integrations install %s",
			harnessID,
			err,
			harnessID,
		)
	}

	return result, nil
}

func noInstallRequiredResult(harnessID registry.Harness, label string) Result {
	return Result{
		Harness:  string(harnessID),
		Path:     label,
		Changed:  false,
		Message:  "no setup required",
		NextStep: "",
		Snippet:  "",
		Error:    "",
	}
}

func installJSONCommandHooks(
	opts Options,
	harnessID registry.Harness,
	plan harness.JSONCommandHookInstallPlan,
) (Result, error) {
	label := installLabel(plan.Label, harnessID, "hooks")
	configLabel := installLabel(plan.ConfigLabel, harnessID, "config")

	return installJSONHookFile(opts, jsonHookFileInstall{
		Harness:                 harnessID,
		Path:                    plan.Path,
		Apply:                   applyJSONCommandHooks(harnessID, plan),
		EncodeError:             "encoding " + label,
		CreateDirError:          "creating " + configLabel + " directory",
		WriteError:              "writing " + label,
		InstalledMessage:        label + " installed",
		AlreadyInstalledMessage: "already installed",
		DryRunMessage:           "dry run: " + label + " not written",
	})
}

func applyJSONCommandHooks(
	harnessID registry.Harness,
	plan harness.JSONCommandHookInstallPlan,
) func(map[string]any) (bool, error) {
	source := managedSource(plan.Source, harnessID)
	desiredByEvent, events, desiredConfig := buildJSONCommandHooks(plan)

	return func(harnessConfig map[string]any) (bool, error) {
		isManaged := isManagedSourceHookCommand(
			source,
			[]map[string]any{harnessConfig, desiredConfig},
		)
		changed := false

		hooks := harnessConfig
		if plan.HooksKey == "" {
			changed = removeWrappedCommandHooks(harnessConfig, isManaged)
		} else {
			var err error

			hooks, err = commandHooksObject(harnessConfig, plan.HooksKey)
			if err != nil {
				return false, err
			}
		}

		for _, event := range events {
			updated, err := upsertManagedCommandHookGroups(
				hooks,
				event,
				desiredByEvent[event],
				isManaged,
			)
			if err != nil {
				return false, err
			}

			changed = changed || updated
		}

		for event := range hooks {
			if _, desired := desiredByEvent[event]; desired {
				continue
			}

			removed := removeManagedJSONHookEvent(
				hooks,
				event,
				isManaged,
				removeManagedCommandHookGroups,
			)
			changed = changed || removed
		}

		return changed, nil
	}
}

func commandHooksObject(harnessConfig map[string]any, key string) (map[string]any, error) {
	value, exists := harnessConfig[key]
	if !exists || value == nil {
		hooks := make(map[string]any)
		harnessConfig[key] = hooks

		return hooks, nil
	}

	hooks, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not an object", harness.ErrHookConfigShape, key)
	}

	return hooks, nil
}

func hookEventList(hooks map[string]any, event string) ([]any, error) {
	value, exists := hooks[event]
	if !exists || value == nil {
		return nil, nil
	}

	definitions, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: hooks.%s is not an array", harness.ErrHookConfigShape, event)
	}

	return definitions, nil
}

func buildJSONCommandHooks(
	plan harness.JSONCommandHookInstallPlan,
) (map[string][]any, []string, map[string]any) {
	desiredByEvent := make(map[string][]any)

	events := make([]string, 0, len(plan.Hooks))
	for _, hook := range plan.Hooks {
		if _, exists := desiredByEvent[hook.Event]; !exists {
			events = append(events, hook.Event)
		}

		desiredByEvent[hook.Event] = append(desiredByEvent[hook.Event], harness.CommandHookGroup(
			hook.Command,
			hook.Matcher,
			plan.StatusMessage,
			cmp.Or(hook.TimeoutSeconds, harness.HookTimeoutSeconds),
		))
	}

	ownedCommands := make([]any, 0, len(plan.Hooks))
	for _, hook := range plan.Hooks {
		ownedCommands = append(ownedCommands, map[string]any{"command": hook.Command})
	}

	desiredConfig := map[string]any{"hooks": ownedCommands}

	return desiredByEvent, events, desiredConfig
}

func installJSONMerge(
	opts Options,
	harnessID registry.Harness,
	plan harness.JSONMergeInstallPlan,
) (Result, error) {
	label := installLabel(plan.Label, harnessID, "hooks")
	configLabel := installLabel(plan.ConfigLabel, harnessID, "config")

	return installJSONHookFile(opts, jsonHookFileInstall{
		Harness:                 harnessID,
		Path:                    plan.Path,
		Apply:                   applyJSONMerge(plan),
		EncodeError:             "encoding " + label,
		CreateDirError:          "creating " + configLabel + " directory",
		WriteError:              "writing " + label,
		InstalledMessage:        label + " installed",
		AlreadyInstalledMessage: "already installed",
		DryRunMessage:           "dry run: " + label + " not written",
	})
}

func applyJSONMerge(
	plan harness.JSONMergeInstallPlan,
) func(map[string]any) (bool, error) {
	return func(config map[string]any) (bool, error) {
		return plan.Merge(config, isManagedSourceHookCommand(plan.Source, []map[string]any{config}))
	}
}

func installManagedTextBlock(
	opts Options,
	harnessID registry.Harness,
	plan harness.ManagedTextBlockInstallPlan,
) (Result, error) {
	current, err := readTextFile(plan.Path)
	if err != nil {
		return Result{}, err
	}

	cleaned, err := removeManagedTextBlock(current, plan.StartMarker, plan.EndMarker)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", plan.Path, err)
	}

	next := appendManagedTextBlock(cleaned, plan.Block)
	if filepath.Ext(plan.Path) == ".toml" && validTOML(cleaned) && !validTOML(next) {
		return Result{}, fmt.Errorf(
			"%w: %s cannot take the managed block",
			harness.ErrHookConfigShape,
			plan.Path,
		)
	}

	changed := current != next
	label := installLabel(plan.Label, harnessID, "hooks")
	configLabel := installLabel(plan.ConfigLabel, harnessID, "config")

	if err := writeInstallFile(
		plan.Path,
		[]byte(next),
		changed,
		opts.DryRun,
		"creating "+configLabel+" directory",
		"writing "+label,
	); err != nil {
		return Result{}, err
	}

	return Result{
		Harness:  string(harnessID),
		Path:     plan.Path,
		Changed:  changed,
		Message:  installMessage(label, changed, opts),
		NextStep: "",
		Snippet:  next,
		Error:    "",
	}, nil
}

func readTextFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("reading %s: %w", path, err)
	}

	return string(data), nil
}

func validTOML(content string) bool {
	var document map[string]any
	return toml.Unmarshal([]byte(content), &document) == nil
}

func removeManagedTextBlock(current string, startMarker string, endMarker string) (string, error) {
	for {
		start := strings.Index(current, startMarker)
		if start < 0 {
			return current, nil
		}

		endOffset := strings.Index(current[start:], endMarker)
		if endOffset < 0 ||
			strings.Contains(current[start+len(startMarker):start+endOffset], startMarker) {
			return "", errManagedBlockMarker
		}

		end := start + endOffset + len(endMarker)
		for end < len(current) && (current[end] == '\r' || current[end] == '\n') {
			end++
		}

		before := strings.TrimRight(current[:start], " \t\r\n")

		after := strings.TrimLeft(current[end:], "\r\n")
		switch {
		case before == "":
			current = after
		case after == "":
			current = before
		default:
			current = before + "\n\n" + after
		}
	}
}

func appendManagedTextBlock(current string, block string) string {
	trimmed := strings.TrimRight(current, " \t\r\n")
	if trimmed == "" {
		return block
	}

	return trimmed + "\n\n" + block
}

func installRenderedPlan(
	opts Options,
	harnessID registry.Harness,
	plan harness.RenderedFileInstallPlan,
) (Result, error) {
	content, err := renderInstallContent(plan.Content, plan.JSONContent)
	if err != nil {
		return Result{}, err
	}

	label := installLabel(plan.Label, harnessID, "artifact")
	configLabel := installLabel(plan.ConfigLabel, harnessID, "artifact")

	return installRenderedFile(opts, renderedFileInstall{
		Harness:                 harnessID,
		Path:                    plan.Path,
		Content:                 content,
		CreateDirError:          "creating " + configLabel + " directory",
		WriteError:              "writing " + label,
		InstalledMessage:        label + " installed",
		AlreadyInstalledMessage: "already installed",
		DryRunMessage:           "dry run: " + label + " not written",
	})
}

func renderInstallContent(content string, jsonContent any) (string, error) {
	if jsonContent == nil {
		return content, nil
	}

	data, err := json.MarshalIndent(jsonContent, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling JSON install content: %w", err)
	}

	return string(append(data, '\n')), nil
}

func installPluginDirectory(
	ctx context.Context,
	opts Options,
	harnessID registry.Harness,
	plan harness.PluginDirectoryInstallPlan,
) (Result, error) {
	plugin, pluginChanged, recovered, err := preparePluginDirectory(ctx, opts, plan)
	if err != nil {
		return Result{}, err
	}

	result, err := installActivePlugin(ctx, opts, harnessID, plan, plugin, pluginChanged, recovered)
	if err != nil {
		return result, err
	}

	retiredChanged, err := removeRetiredPlugins(ctx, opts, harnessID, plan)
	if retiredChanged && !result.Changed {
		result.Changed = true
		result.Message = installMessage(
			installLabel(plan.Label, harnessID, "plugin"),
			true,
			opts,
		)
	}

	return result, err
}

func installActivePlugin(
	ctx context.Context,
	opts Options,
	harnessID registry.Harness,
	plan harness.PluginDirectoryInstallPlan,
	plugin pluginDirectoryInstall,
	pluginChanged bool,
	recovered bool,
) (Result, error) {
	if plan.Registration != nil && !opts.preserveRegistration {
		return newRegisteredPlugin(
			plan,
			harnessID,
		).install(ctx, opts, plugin, pluginChanged, recovered)
	}

	if pluginChanged && !opts.DryRun {
		_, commit, err := plugin.installStaged()
		if err != nil {
			return Result{}, err
		}

		if err := commit(); err != nil {
			return Result{}, err
		}
	}

	changed := pluginChanged || recovered

	return Result{
		Harness:  string(harnessID),
		Path:     plugin.dir,
		Changed:  changed,
		Message:  installMessage(installLabel(plan.Label, harnessID, "plugin"), changed, opts),
		NextStep: "",
		Snippet:  plugin.snippet(),
		Error:    "",
	}, nil
}

func rollbackPluginDirectory(rollback func() error, cause error) error {
	if rollback == nil {
		return cause
	}

	if err := rollback(); err != nil {
		return errors.Join(cause, fmt.Errorf("rolling back plugin directory: %w", err))
	}

	return cause
}

func writeFileAtomic(path string, data []byte, createDirError string, writeError string) error {
	return harness.WriteFileAtomicMode(path, data, 0o600, createDirError, writeError)
}

func managedSource(source string, harnessID registry.Harness) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return string(harnessID) + "-hook"
	}

	return source
}

func isManagedSourceHookCommand(source string, configs []map[string]any) func(string) bool {
	nativeID := nativeHookIDForSource(source)

	binaries := make(map[string]bool)
	for _, config := range configs {
		collectOwnedHookBinaries(config, source, nativeID, binaries)
	}

	return func(command string) bool {
		if harness.IsManagedSourceCommand(command, source) {
			return true
		}

		if nativeID == "" {
			return false
		}

		return canonicalNativeHookCommand(command, nativeID, binaries)
	}
}

func nativeHookIDForSource(source string) registry.Harness {
	for _, adapter := range adapters.All() {
		if adapter.Definition().IntegrationSource != source {
			continue
		}

		if _, ok := adapter.(harness.HookAdapter); ok {
			return adapter.Definition().ID
		}

		break
	}

	return ""
}

func canonicalNativeHookCommand(
	command string,
	nativeID registry.Harness,
	binaries map[string]bool,
) bool {
	binary, ok := harness.ParseNativeHookCommand(command, nativeID)

	return ok && binaries[binary]
}

func collectOwnedHookBinaries(
	value any,
	source string,
	nativeID registry.Harness,
	binaries map[string]bool,
) {
	switch value := value.(type) {
	case map[string]any:
		if binary := ownedHookBinary(value, source, nativeID); binary != "" {
			binaries[binary] = true
		}

		for _, child := range value {
			collectOwnedHookBinaries(child, source, nativeID, binaries)
		}
	case []any:
		for _, child := range value {
			collectOwnedHookBinaries(child, source, nativeID, binaries)
		}
	}
}

func ownedHookBinary(
	hook map[string]any,
	source string,
	nativeID registry.Harness,
) string {
	command, ok := hook["command"].(string)
	if !ok {
		return ""
	}

	tagged := harness.IsManagedSourceCommand(command, source)

	marked := hook["statusMessage"] == managedMarker
	if !tagged && !marked {
		return ""
	}

	words, err := shlex.Split(command)
	if err != nil || len(words) < 3 {
		return ""
	}

	binary := words[0]
	if tagged && words[1] == "report" {
		return binary
	}

	if marked && nativeID != "" {
		if _, ok := harness.ParseNativeHookCommand(command, nativeID); ok {
			return binary
		}
	}

	return ""
}

func installLabel(value string, harnessID registry.Harness, suffix string) string {
	value = strings.TrimSpace(value)
	if value != "" {
		return value
	}

	return string(harnessID) + " " + suffix
}

func installMessage(label string, changed bool, opts Options) string {
	if opts.DryRun {
		return "dry run: " + label + " not written"
	}

	if !changed {
		return "already installed"
	}

	return label + " installed"
}

func preparePluginDirectory(
	ctx context.Context,
	opts Options,
	plan harness.PluginDirectoryInstallPlan,
) (pluginDirectoryInstall, bool, bool, error) {
	files, order, err := renderPluginFiles(plan)
	if err != nil {
		return pluginDirectoryInstall{}, false, false, err
	}

	plugin := newPluginDirectoryInstall(plan, files, order)

	recovery, err := plugin.inspectRecovery()
	if err != nil {
		return pluginDirectoryInstall{}, false, false, err
	}

	view := plugin

	pending := len(recovery.cleanup) != 0
	if pending && !opts.DryRun {
		if err := plugin.applyRecovery(recovery); err != nil {
			return pluginDirectoryInstall{}, false, false, err
		}
	} else if recovery.restore != "" {
		// In a dry run, validate what recovery would put at the target,
		// without reading absent target files as if this were a fresh install.
		view.dir = recovery.restore
	}

	missingMarker, err := newRegisteredPlugin(plan, opts.Harness).missingMarker(ctx, view.dir)
	if err != nil {
		return pluginDirectoryInstall{}, false, false, err
	}

	if err := view.ensureManaged(opts.Force || missingMarker); err != nil {
		return pluginDirectoryInstall{}, false, false, err
	}

	pluginChanged, err := view.needsUpdate()
	if err != nil {
		return pluginDirectoryInstall{}, false, false, err
	}

	return plugin, pluginChanged, pending, nil
}
