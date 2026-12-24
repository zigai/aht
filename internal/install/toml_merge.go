package install

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/pkg/registry"
)

func installTOMLMerge(
	opts Options,
	harnessID registry.Harness,
	plan harness.TOMLMergeInstallPlan,
) (Result, error) {
	current, err := readTextFile(plan.Path)
	if err != nil {
		return Result{}, err
	}

	config, err := decodeTOMLObject(plan.Path, current)
	if err != nil {
		return Result{}, err
	}

	isManaged := tomlManagedCommandMatcher(harnessID, plan.Source)

	merged, err := plan.Merge(config, isManaged)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", plan.Path, err)
	}

	marker := ""
	if plan.Identity.ID != "" {
		marker = plan.Identity.Marker("# ")
	}

	changed := tomlMergeChanged(current, marker, merged, config, plan, isManaged)

	next := current

	if changed {
		encoded, err := encodeTOMLWithMarker(config, marker)
		if err != nil {
			label := installLabel(plan.Label, harnessID, "hooks")
			return Result{}, fmt.Errorf("%s: encoding %s: %w", plan.Path, label, err)
		}

		next = encoded
	}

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

func removeTOMLMerge(
	opts Options,
	harnessID registry.Harness,
	plan harness.TOMLMergeInstallPlan,
) (Result, error) {
	current, err := readTextFile(plan.Path)
	if err != nil {
		return Result{}, err
	}

	if current == "" {
		return removeResult(harnessID, plan.Path, false, opts), nil
	}

	config, err := decodeTOMLObject(plan.Path, current)
	if err != nil {
		return Result{}, err
	}

	removedHooks := plan.Remove(config, tomlManagedCommandMatcher(harnessID, plan.Source))
	withoutMarker, removedMarker := stripTOMLMarkers(current, plan.Identity)
	changed := removedHooks || removedMarker

	if changed && !opts.DryRun {
		if err := writeRemovedTOML(plan.Path, config, withoutMarker, removedHooks); err != nil {
			return Result{}, err
		}
	}

	return removeResult(harnessID, plan.Path, changed, opts), nil
}

func tomlMergeChanged(
	current string,
	marker string,
	merged bool,
	config map[string]any,
	plan harness.TOMLMergeInstallPlan,
	isManaged func(string) bool,
) bool {
	if merged {
		return true
	}

	if marker == "" {
		return false
	}

	if hasAnyTOMLMarker(current, plan.Identity) {
		return !hasExactTOMLMarker(current, marker)
	}

	return !hasManagedEntries(config, plan, isManaged)
}

func writeRemovedTOML(
	path string,
	config map[string]any,
	withoutMarker string,
	removedHooks bool,
) error {
	next := withoutMarker

	if removedHooks {
		encoded, err := encodeTOMLWithMarker(config, "")
		if err != nil {
			return fmt.Errorf("encoding cleaned integration config: %w", err)
		}

		next = encoded
	}

	return writeFileAtomic(
		path,
		[]byte(next),
		"creating config directory",
		"writing cleaned integration config",
	)
}

func decodeTOMLObject(path string, content string) (map[string]any, error) {
	if len(bytes.TrimSpace([]byte(content))) == 0 {
		return make(map[string]any), nil
	}

	config := make(map[string]any)
	if err := toml.Unmarshal([]byte(content), &config); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}

	return config, nil
}

func encodeTOMLWithMarker(config map[string]any, marker string) (string, error) {
	if len(config) == 0 {
		return marker, nil
	}

	data, err := toml.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("marshaling TOML config: %w", err)
	}

	body := string(data)
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}

	if marker == "" {
		return body, nil
	}

	return marker + body, nil
}

func tomlManagedCommandMatcher(harnessID registry.Harness, source string) func(string) bool {
	resolvedSource := managedSource(source, harnessID)
	nativeID := nativeHookIDForSource(resolvedSource)

	return func(command string) bool {
		if harness.IsManagedSourceCommand(command, resolvedSource) {
			return true
		}

		if nativeID != "" {
			if _, ok := harness.ParseNativeHookCommand(command, nativeID); ok {
				return true
			}
		}

		return false
	}
}

func hasExactTOMLMarker(content string, marker string) bool {
	return marker != "" && strings.Contains(strings.ReplaceAll(content, "\r\n", "\n"), marker)
}

func hasAnyTOMLMarker(content string, identity harness.ArtifactIdentity) bool {
	parsed, ok := harness.ParseArtifactIdentity(content)
	if !ok {
		return false
	}

	if identity.ID != "" && parsed.ID != "" && parsed.ID != identity.ID {
		return false
	}

	if identity.Source != "" && parsed.Source != "" && parsed.Source != identity.Source {
		return false
	}

	return true
}

func hasManagedEntries(
	config map[string]any,
	plan harness.TOMLMergeInstallPlan,
	isManaged func(string) bool,
) bool {
	return plan.Inspect != nil && plan.Inspect(config, isManaged)
}

func inspectTOMLMerge(
	plan harness.TOMLMergeInstallPlan,
	harnessID registry.Harness,
) ([]inspectedArtifact, error) {
	data, err := os.ReadFile(plan.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []inspectedArtifact{{path: plan.Path, status: ArtifactMissing}}, nil
		}

		return nil, fmt.Errorf("reading integration artifact %s: %w", plan.Path, err)
	}

	content := string(data)

	status := classifySharedArtifactContent(content, harnessID)
	if status == ArtifactCurrent || status == ArtifactStale {
		return []inspectedArtifact{{path: plan.Path, status: status}}, nil
	}

	if plan.Inspect == nil {
		return []inspectedArtifact{{path: plan.Path, status: ArtifactMissing}}, nil
	}

	config, err := decodeTOMLObject(plan.Path, content)
	if err != nil {
		return nil, err
	}

	if plan.Inspect(config, tomlManagedCommandMatcher(harnessID, plan.Source)) {
		return []inspectedArtifact{{path: plan.Path, status: ArtifactCurrent}}, nil
	}

	return []inspectedArtifact{{path: plan.Path, status: ArtifactMissing}}, nil
}

func stripTOMLMarkers(content string, identity harness.ArtifactIdentity) (string, bool) {
	if !hasAnyTOMLMarker(content, identity) {
		return content, false
	}

	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	removed := false

	for _, line := range lines {
		if isManagedMarkerLine(line) {
			removed = true
			continue
		}

		kept = append(kept, line)
	}

	if !removed {
		return content, false
	}

	next := strings.Join(kept, "\n")
	if strings.TrimSpace(next) == "" {
		return "", true
	}

	return next, true
}

func isManagedMarkerLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "#") {
		return false
	}

	body := strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))

	return body == harness.ManagedMarker ||
		strings.HasPrefix(body, "AHT_INTEGRATION_ID=") ||
		strings.HasPrefix(body, "AHT_INTEGRATION_VERSION=") ||
		strings.HasPrefix(body, "AHT_SOURCE=")
}
