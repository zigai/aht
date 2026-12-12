package install

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/pkg/registry"
)

func TestInstallFxWritesHooksEnablesSettingsAndTrusts(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("FX_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Seed existing settings.json so we verify existing user settings survive.
	settingsPath := filepath.Join(home, "settings.json")
	if err := os.WriteFile(
		settingsPath,
		[]byte(`{"model":"anthropic/claude-sonnet-4-6"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	writeFakeFxCLI(t, binDir)

	result, err := Run(t.Context(), Options{
		Harness: registry.Harness("fx"),
		Binary:  testInstallBinary,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	if !result.Changed {
		t.Fatal("expected initial fx install to report changed")
	}

	hooksPath := filepath.Join(home, "hooks.json")
	if result.Path != hooksPath {
		t.Fatalf("result.Path = %q, want %q", result.Path, hooksPath)
	}

	settingsData, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	var settings map[string]any
	if err := json.Unmarshal(settingsData, &settings); err != nil {
		t.Fatal(err)
	}

	if settings["model"] != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("existing settings lost: %#v", settings)
	}

	experimental, ok := settings["experimental"].(map[string]any)
	if !ok || experimental["hooks"] != true {
		t.Fatalf("expected experimental.hooks=true, got %#v", settings["experimental"])
	}

	hooksData, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"SessionStart",
		"UserPromptSubmit",
		"PermissionRequest",
		"PostToolUse",
		"Stop",
		"StopFailure",
		"Interrupt",
		"SessionEnd",
		"--reporter fx-hook",
		"--multi-session",
	} {
		if !strings.Contains(string(hooksData), want) {
			t.Fatalf("expected %q in installed fx hooks.json:\n%s", want, hooksData)
		}
	}

	status, err := Inspect(t.Context(), registry.Harness("fx"), testInstallBinary)
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("Inspect = %+v, %v; want current", status, err)
	}

	// Simulate untrusted state by removing the fake trust marker.
	if err := os.Remove(filepath.Join(home, "hooks-trust.json")); err != nil {
		t.Fatal(err)
	}

	status, err = Inspect(t.Context(), registry.Harness("fx"), testInstallBinary)
	if err != nil || status.Status != ArtifactStale {
		t.Fatalf("Inspect without trust = %+v, %v; want stale", status, err)
	}

	removed, err := Remove(t.Context(), Options{
		Harness: registry.Harness("fx"),
		Binary:  testInstallBinary,
	})
	if err != nil || !removed.Changed {
		t.Fatalf("Remove = %+v, %v; want changed", removed, err)
	}

	status, err = Inspect(t.Context(), registry.Harness("fx"), testInstallBinary)
	if err != nil || status.Status != ArtifactMissing {
		t.Fatalf("Inspect after remove = %+v, %v; want missing", status, err)
	}
}

func installFakeFxCLI(t *testing.T) {
	t.Helper()

	binDir := t.TempDir()
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFakeFxCLI(t, binDir)
}

func writeFakeFxCLI(t *testing.T, binDir string) {
	t.Helper()

	script := `#!/bin/sh
set -eu
if [ "${1:-}" != "hook" ]; then
  exit 1
fi
sub="${2:-}"
trust_file="$FX_HOME/hooks-trust.json"
hooks_file="$FX_HOME/hooks.json"
settings_file="$FX_HOME/settings.json"
case "$sub" in
  trust)
    printf '{"version":1,"approved":[]}\n' > "$trust_file"
    printf '{"kind":"hook_trust","trusted":[],"file":"%s"}\n' "$trust_file"
    ;;
  list)
    python3 - "$hooks_file" "$settings_file" "$trust_file" <<'PY'
import json, os, sys
hooks_file, settings_file, trust_file = sys.argv[1:4]
enabled = False
if os.path.exists(settings_file):
    s = json.load(open(settings_file))
    enabled = bool(s.get("experimental", {}).get("hooks"))
trusted = os.path.exists(trust_file)
hooks = []
if os.path.exists(hooks_file):
    doc = json.load(open(hooks_file))
    for event, groups in doc.get("hooks", {}).items():
        for group in groups:
            for item in group.get("hooks", []):
                hooks.append({
                    "event": event,
                    "command": item.get("command", ""),
                    "layer": "profile",
                    "file": os.path.abspath(hooks_file),
                    "status": "trusted" if trusted else "waiting",
                })
print(json.dumps({"kind": "hook_list", "enabled": enabled, "trust_refused": False, "hooks": hooks, "problems": []}))
PY
    ;;
  *)
    exit 1
    ;;
esac
`

	path := filepath.Join(binDir, "fx")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestInstallFxDryRunDoesNotRequireCLIOrMutateFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())
	t.Setenv("PATH", t.TempDir())

	result, err := Run(t.Context(), Options{
		Harness: registry.Harness("fx"),
		Binary:  testInstallBinary,
		DryRun:  true,
	})
	if err != nil || !result.Changed {
		t.Fatalf("dry-run Run = %+v, %v; want changed without CLI", result, err)
	}

	for _, name := range []string{"hooks.json", "settings.json"} {
		if _, statErr := os.Stat(filepath.Join(home, name)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dry-run should not create %s: %v", name, statErr)
		}
	}
}

func TestInstallFxPreservesUserHooksAcrossInstallAndRemove(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FX_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())
	installFakeFxCLI(t)

	hooksPath := filepath.Join(home, "hooks.json")

	initial := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user-stop"}]}]}}` + "\n"
	if err := os.WriteFile(hooksPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(t.Context(), Options{
		Harness: registry.Harness("fx"),
		Binary:  testInstallBinary,
	}); err != nil {
		t.Fatalf("Run error: %v", err)
	}

	installed, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(installed), "echo user-stop") {
		t.Fatalf("user hook lost after install:\n%s", installed)
	}

	if _, err := Remove(t.Context(), Options{
		Harness: registry.Harness("fx"),
		Binary:  testInstallBinary,
	}); err != nil {
		t.Fatalf("Remove error: %v", err)
	}

	afterRemove, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(afterRemove), "echo user-stop") ||
		strings.Contains(string(afterRemove), "--reporter fx-hook") {
		t.Fatalf("unexpected hooks.json after remove:\n%s", afterRemove)
	}
}
