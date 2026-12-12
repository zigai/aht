package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestInstallJcodePreservesUserHooksAndRemovesCleanly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	configPath := filepath.Join(home, "config.toml")

	initial := `[provider]
default_provider = "opencode-go"

[hooks]
turn_end = "~/bin/notify-user"
pre_tool = ["~/bin/policy-check"]
`
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	if !result.Changed {
		t.Fatal("expected initial jcode install to report changed")
	}

	if result.Path != configPath {
		t.Fatalf("result.Path = %q, want %q", result.Path, configPath)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("installed config.toml is not valid TOML: %v\n%s", err, data)
	}

	provider, ok := parsed["provider"].(map[string]any)
	if !ok || provider["default_provider"] != "opencode-go" {
		t.Fatalf("provider config not preserved: %#v", parsed["provider"])
	}

	hooks, ok := parsed["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("missing hooks table: %#v", parsed)
	}

	turnEnd, ok := hooks["turn_end"].([]any)
	if !ok || len(turnEnd) != 2 || turnEnd[0] != "~/bin/notify-user" {
		t.Fatalf("expected user turn_end hook preserved alongside aht hook: %#v", hooks["turn_end"])
	}

	if _, ok := hooks["pre_tool"]; !ok {
		t.Fatalf("expected user pre_tool hook preserved: %#v", hooks)
	}

	for _, event := range []string{"session_start", "turn_start", "post_tool", "turn_end", "session_end"} {
		if _, exists := hooks[event]; !exists {
			t.Fatalf("expected %s hook installed: %#v", event, hooks)
		}
	}

	status, err := Inspect(t.Context(), registry.Harness("jcode"), testInstallBinary)
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("Inspect = %+v, %v; want current", status, err)
	}

	// Re-running install must be a no-op.
	second, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	})
	if err != nil || second.Changed {
		t.Fatalf("second Run = %+v, %v; want unchanged", second, err)
	}

	// Stripping comments (as external TOML writers do) must still inspect current.
	withoutComments := stripCommentLines(string(data))
	if err := os.WriteFile(configPath, []byte(withoutComments), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err = Inspect(t.Context(), registry.Harness("jcode"), testInstallBinary)
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("Inspect after comment strip = %+v, %v; want current", status, err)
	}

	// Remove must strip only managed hooks and preserve user hooks.
	removed, err := Remove(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	})
	if err != nil || !removed.Changed {
		t.Fatalf("Remove = %+v, %v; want changed", removed, err)
	}

	cleanedBytes, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	var cleaned map[string]any
	if err := toml.Unmarshal(cleanedBytes, &cleaned); err != nil {
		t.Fatalf("cleaned config.toml invalid: %v", err)
	}

	cleanedHooks, ok := cleaned["hooks"].(map[string]any)
	if !ok || cleanedHooks["turn_end"] != "~/bin/notify-user" {
		t.Fatalf("expected user turn_end restored: %#v", cleaned["hooks"])
	}

	if _, exists := cleanedHooks["session_start"]; exists {
		t.Fatalf("expected managed session_start removed: %#v", cleanedHooks)
	}

	status, err = Inspect(t.Context(), registry.Harness("jcode"), testInstallBinary)
	if err != nil || status.Status != ArtifactMissing {
		t.Fatalf("Inspect after remove = %+v, %v; want missing", status, err)
	}
}

func stripCommentLines(text string) string {
	lines := strings.Split(text, "\n")

	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		kept = append(kept, line)
	}

	return strings.Join(kept, "\n")
}

func TestInstallJcodeDryRunDoesNotMutate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	configPath := filepath.Join(home, "config.toml")

	dryInstall, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
		DryRun:  true,
	})
	if err != nil || !dryInstall.Changed {
		t.Fatalf("dry-run Run = %+v, %v; want changed", dryInstall, err)
	}

	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run should not create config.toml: err=%v", err)
	}

	// Real install followed by dry-run remove must leave file identical.
	if _, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	}); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	dryRemove, err := Remove(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
		DryRun:  true,
	})
	if err != nil || !dryRemove.Changed {
		t.Fatalf("dry-run Remove = %+v, %v; want changed", dryRemove, err)
	}

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(after) != string(before) {
		t.Fatal("dry-run Remove mutated config.toml")
	}
}

func TestInstallJcodeStaleVersionAndRetiredEventCleanup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	configPath := filepath.Join(home, "config.toml")

	stale := `# aht managed integration
# AHT_INTEGRATION_ID=jcode
# AHT_INTEGRATION_VERSION=0
# AHT_SOURCE=jcode-hook
[hooks]
pre_tool = ["~/bin/user-policy", "/old/aht --json hook jcode --event pre_tool"]
session_start = "/old/aht --json hook jcode --event session_start"
turn_start = "/old/aht --json hook jcode --event turn_start"
post_tool = "/old/aht --json hook jcode --event post_tool"
turn_end = ["~/bin/notify", "/old/aht --json hook jcode --event turn_end"]
session_end = "/old/aht --json hook jcode --event session_end"
`
	if err := os.WriteFile(configPath, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err := Inspect(t.Context(), registry.Harness("jcode"), "/old/aht")
	if err != nil || status.Status != ArtifactStale {
		t.Fatalf("Inspect on stale version = %+v, %v; want stale", status, err)
	}

	result, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  "/new/aht",
	})
	if err != nil || !result.Changed {
		t.Fatalf("reinstall = %+v, %v; want changed", result, err)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}

	hooks, ok := parsed["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("missing hooks table: %#v", parsed)
	}

	if hooks["pre_tool"] != "~/bin/user-policy" {
		t.Fatalf(
			"expected retired managed pre_tool hook removed while keeping user hook: %#v",
			hooks["pre_tool"],
		)
	}

	turnEnd, ok := hooks["turn_end"].([]any)
	if !ok || len(turnEnd) != 2 || turnEnd[0] != "~/bin/notify" {
		t.Fatalf("unexpected upgraded turn_end: %#v", hooks["turn_end"])
	}

	upgradedCmd, ok := turnEnd[1].(string)
	if !ok || !strings.Contains(upgradedCmd, "/new/aht") {
		t.Fatalf("unexpected upgraded turn_end command: %#v", turnEnd[1])
	}

	status, err = Inspect(t.Context(), registry.Harness("jcode"), "/new/aht")
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("Inspect after upgrade = %+v, %v; want current", status, err)
	}
}

func TestInstallJcodeRejectsBadConfigShapes(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		wantShape bool
	}{
		{
			name:      "invalid toml syntax",
			content:   "[hooks\nbroken =",
			wantShape: false,
		},
		{
			name:      "hooks is not a table",
			content:   `hooks = "invalid"` + "\n",
			wantShape: true,
		},
		{
			name:      "event value is integer",
			content:   "[hooks]\nturn_end = 123\n",
			wantShape: true,
		},
		{
			name:      "event list contains non-string",
			content:   "[hooks]\nturn_end = [\"ok\", 42]\n",
			wantShape: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("JCODE_HOME", home)
			t.Setenv(registry.StateDirEnv, t.TempDir())

			configPath := filepath.Join(home, "config.toml")
			if err := os.WriteFile(configPath, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := Run(t.Context(), Options{
				Harness: registry.Harness("jcode"),
				Binary:  testInstallBinary,
			})
			if err == nil {
				t.Fatal("expected error for invalid config shape")
			}

			if test.wantShape && !errors.Is(err, harness.ErrHookConfigShape) {
				t.Fatalf("error = %v, want ErrHookConfigShape", err)
			}

			after, readErr := os.ReadFile(configPath)
			if readErr != nil {
				t.Fatal(readErr)
			}

			if string(after) != test.content {
				t.Fatalf(
					"config.toml mutated on error: got %q, want %q",
					string(after),
					test.content,
				)
			}
		})
	}
}

func TestRemoveJcodeMissingAndManagedOnlyConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JCODE_HOME", home)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	configPath := filepath.Join(home, "config.toml")

	// Removing when config.toml does not exist must be a no-op.
	noop, err := Remove(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	})
	if err != nil || noop.Changed {
		t.Fatalf("Remove on missing file = %+v, %v; want unchanged", noop, err)
	}

	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove should not create missing config.toml: %v", err)
	}

	// Installing into an empty dir then removing leaves no [hooks] table.
	if _, err := Run(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	}); err != nil {
		t.Fatal(err)
	}

	removed, err := Remove(t.Context(), Options{
		Harness: registry.Harness("jcode"),
		Binary:  testInstallBinary,
	})
	if err != nil || !removed.Changed {
		t.Fatalf("Remove = %+v, %v; want changed", removed, err)
	}

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	if strings.TrimSpace(string(after)) != "" {
		t.Fatalf(
			"expected empty config.toml after removing managed-only hooks, got %q",
			string(after),
		)
	}
}
