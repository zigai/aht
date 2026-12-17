package install

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/registry"
)

var errTestManifestWrite = errors.New("manifest write failed")

func TestInstallRemoveRoundTripForEveryHarness(t *testing.T) {
	installFakeOpenClawCLI(t)
	installFakeHermesCLI(t)
	installFakeCodexCLI(t)
	installFakeFxCLI(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("COPILOT_HOME", filepath.Join(home, ".copilot"))
	t.Setenv("CLINE_DIR", filepath.Join(home, ".cline"))
	t.Setenv("KIMI_CODE_HOME", filepath.Join(home, ".kimi-code"))
	t.Setenv("GROK_HOME", filepath.Join(home, ".grok"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))

	for _, harnessID := range adapters.Harnesses() {
		result, err := Run(t.Context(), Options{Harness: harnessID, Binary: testInstallBinary})
		if err != nil {
			t.Fatalf("install %s: %v", harnessID, err)
		}

		if noInstallRequiredHarness(t, harnessID) {
			if result.Changed || result.Message != "no setup required" || result.Path == "" {
				t.Fatalf("install %s no-op result = %+v", harnessID, result)
			}

			status, inspectErr := Inspect(t.Context(), harnessID, testInstallBinary)
			if inspectErr != nil || status.Status != ArtifactCurrent ||
				status.Message != "no setup required" {
				t.Fatalf("no-setup %s status = %+v, %v", harnessID, status, inspectErr)
			}

			removed, removeErr := Remove(
				t.Context(),
				Options{Harness: harnessID, Binary: testInstallBinary},
			)
			if removeErr != nil || removed.Changed || removed.Path != result.Path {
				t.Fatalf("no-setup %s removal = %+v, %v", harnessID, removed, removeErr)
			}

			continue
		}

		if !result.Changed {
			t.Fatalf("install %s did not change artifact", harnessID)
		}

		status, err := Inspect(t.Context(), harnessID, testInstallBinary)
		if err != nil {
			t.Fatalf("inspect installed %s: %v", harnessID, err)
		}

		if status.Status != ArtifactCurrent {
			t.Fatalf("installed %s status = %q: %#v", harnessID, status.Status, status)
		}

		dryRun, err := Remove(
			t.Context(),
			Options{Harness: harnessID, Binary: testInstallBinary, DryRun: true},
		)
		if err != nil || !dryRun.Changed {
			t.Fatalf("dry-run removal of %s = %+v, %v", harnessID, dryRun, err)
		}

		status, err = Inspect(t.Context(), harnessID, testInstallBinary)
		if err != nil || status.Status != ArtifactCurrent {
			t.Fatalf("dry-run removal changed %s: %+v, %v", harnessID, status, err)
		}

		removed, err := Remove(t.Context(), Options{Harness: harnessID, Binary: testInstallBinary})
		if err != nil {
			t.Fatalf("remove %s: %v", harnessID, err)
		}

		if !removed.Changed {
			t.Fatalf("remove %s did not change artifact", harnessID)
		}

		status, err = Inspect(t.Context(), harnessID, testInstallBinary)
		if err != nil {
			t.Fatalf("inspect removed %s: %v", harnessID, err)
		}

		if status.Status != ArtifactMissing {
			t.Fatalf("removed %s status = %q: %#v", harnessID, status.Status, status)
		}

		removed, err = Remove(t.Context(), Options{Harness: harnessID, Binary: testInstallBinary})
		if err != nil || removed.Changed {
			t.Fatalf("second removal of %s was not idempotent: %+v, %v", harnessID, removed, err)
		}
	}
}

func TestRemoveDeletesStaleManagedRenderedArtifact(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	path := filepath.Join(dir, "extensions", piExtensionName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	stale := "aht managed integration\nAHT_INTEGRATION_ID=pi\nAHT_INTEGRATION_VERSION=5\n"
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("pi"), Binary: testInstallBinary},
	)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Changed {
		t.Fatal("stale integration removal did not report a change")
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale managed artifact still exists: %v", err)
	}
}

func TestRemovePreservesUserHooksInSharedConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QWEN_HOME", dir)
	path := filepath.Join(dir, "settings.json")
	userCommand := "custom-tool"

	initial := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + userCommand + `"}]}]}}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(
		t.Context(),
		Options{Harness: registry.Harness("qwen"), Binary: testInstallBinary},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("qwen"), Binary: testInstallBinary},
	); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(data), userCommand) ||
		strings.Contains(string(data), "--reporter qwen-hook") {
		t.Fatalf("user hook was not preserved cleanly: %s", data)
	}
}

func TestRemoveDeletesNativeWatchersWithoutReportingHooks(t *testing.T) {
	for _, test := range []struct {
		name   string
		event  string
		binary string
	}{
		{"session-start", "SessionStart", "aht"},
		{"file-changed", "FileChanged", "aht"},
		{"custom-binary", "FileChanged", "'/opt/tools/renamed tracker'"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertNativeWatcherRemoval(t, test.event, test.binary)
		})
	}
}

func assertNativeWatcherRemoval(t *testing.T, event string, binary string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	path := filepath.Join(dir, "settings.json")
	command := binary + " --json hook claude --event " + event
	userHook := map[string]any{
		"type":          "command",
		"command":       "echo \"" + command + "\"",
		"statusMessage": "aht managed integration",
	}
	group := map[string]any{"hooks": []any{
		map[string]any{
			"type":          "command",
			"command":       command,
			"statusMessage": "aht managed integration",
		},
		userHook,
	}}
	config := map[string]any{"theme": "dark", "hooks": map[string]any{
		event: []any{group},
	}}

	body, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	options := Options{Harness: registry.Harness("claude"), DryRun: true}
	if result, err := Remove(t.Context(), options); err != nil || !result.Changed {
		t.Fatalf("dry-run removal = %+v, %v", result, err)
	}

	if data := readTestFile(t, path, "reading dry-run config"); string(data) != string(body) {
		t.Fatalf("dry-run changed config: %s", data)
	}

	options.DryRun = false
	if result, err := Remove(t.Context(), options); err != nil || !result.Changed {
		t.Fatalf("watcher removal = %+v, %v", result, err)
	}

	want := map[string]any{"theme": "dark", "hooks": map[string]any{
		event: []any{map[string]any{"hooks": []any{userHook}}},
	}}

	data := readTestFile(t, path, "reading removed watcher")
	if got := decodeTestJSONObject(t, data, "removed watcher"); !reflect.DeepEqual(got, want) {
		t.Fatalf("remaining config = %#v, want %#v", got, want)
	}

	if result, err := Remove(t.Context(), options); err != nil || result.Changed {
		t.Fatalf("second removal = %+v, %v", result, err)
	}
}

func TestRemoveDeletesManagedHooksFromDroppedEvents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")
	userCommand := "custom-tool"

	initial := `{"hooks":{"SubagentStop":[{"hooks":[` +
		`{"type":"command","command":"aht report claude --activity ` +
		`idle --event SubagentStop --reporter-version 9 --reporter ` +
		`claude-hook --raw-stdin --quiet"},` +
		`{"type":"command","command":"` + userCommand + `"}]}]}}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("claude"), Binary: testInstallBinary},
	); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(data), userCommand) ||
		strings.Contains(string(data), "--reporter claude-hook") {
		t.Fatalf("managed hook from a dropped event was not removed cleanly: %s", data)
	}
}

func TestInspectReportsManagedCommandWithUnexpectedBinaryAsStale(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	if _, err := Run(
		t.Context(),
		Options{Harness: registry.Harness("claude"), Binary: testInstallBinary},
	); err != nil {
		t.Fatal(err)
	}

	status, err := Inspect(t.Context(), registry.Harness("claude"), "/different/aht")
	if err != nil || status.Status != ArtifactStale {
		t.Fatalf("unexpected binary status = %+v, %v", status, err)
	}
}

func TestRemoveRefusesForeignOwnedFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("COPILOT_HOME", dir)

	path := filepath.Join(dir, "hooks", copilotHookFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(`{"version":1,"hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err := Inspect(t.Context(), registry.Harness("copilot"), testInstallBinary)
	if err != nil || status.Status != ArtifactForeign {
		t.Fatalf("foreign status = %+v, %v", status, err)
	}

	if _, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("copilot"), Binary: testInstallBinary},
	); err == nil {
		t.Fatal("expected foreign integration removal to fail")
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("foreign file was removed: %v", err)
	}
}

func TestRemoveRefusesExtensionOwnedByAnotherHarness(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	installed, err := Run(
		t.Context(),
		Options{Harness: registry.Harness("omp"), Binary: testInstallBinary},
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("pi"), Binary: testInstallBinary},
	); !errors.Is(
		err,
		errForeignFile,
	) {
		t.Fatalf("Pi removal error = %v, want errForeignFile", err)
	}

	data, err := os.ReadFile(installed.Path)
	if err != nil {
		t.Fatalf("OMP extension was removed: %v", err)
	}

	if !strings.Contains(string(data), "AHT_INTEGRATION_ID=omp") {
		t.Fatalf("unexpected shared extension contents: %s", data)
	}
}

func TestPluginRemovalRollsBackDirectoryWhenManifestWriteFails(t *testing.T) {
	root := t.TempDir()

	pluginDir := filepath.Join(root, "plugin")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}

	pluginFile := filepath.Join(pluginDir, "index.ts")
	if err := os.WriteFile(pluginFile, []byte("managed plugin"), 0o600); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(root, "import_manifest.json")

	originalManifest := []byte("{\n  \"imports\": []\n}\n")
	if err := os.WriteFile(manifestPath, originalManifest, 0o600); err != nil {
		t.Fatal(err)
	}

	plan := harness.PluginDirectoryInstallPlan{
		Dir: pluginDir,
	}

	err := applyPluginRemoval(
		plan,
		true,
		func() error { return errTestManifestWrite },
		nil,
	)
	if !errors.Is(err, errTestManifestWrite) {
		t.Fatalf("plugin removal error = %v, want injected manifest failure", err)
	}

	if data, err := os.ReadFile(pluginFile); err != nil || string(data) != "managed plugin" {
		t.Fatalf("plugin directory was not restored: data=%q err=%v", data, err)
	}

	if data, err := os.ReadFile(
		manifestPath,
	); err != nil ||
		string(data) != string(originalManifest) {
		t.Fatalf("manifest rollback = %q, err=%v", data, err)
	}
}

var (
	errTestFinalizeSync   = errors.New("sync failed after backup deletion")
	errTestBackupDeletion = errors.New("backup deletion failed")
)

func setupPluginRemovalTestDir(
	t *testing.T,
) (string, []byte, harness.PluginDirectoryInstallPlan) {
	t.Helper()
	root := t.TempDir()

	pluginDir := filepath.Join(root, "plugin")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(pluginDir, "index.ts"),
		[]byte("plugin"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(root, "manifest.json")

	originalManifest := []byte("{\"imports\":[{\"name\":\"plugin\"}]}\n")
	if err := os.WriteFile(manifestPath, originalManifest, 0o600); err != nil {
		t.Fatal(err)
	}

	plan := harness.PluginDirectoryInstallPlan{
		Dir: pluginDir,
	}

	return manifestPath, originalManifest, plan
}

func testRemovalSyncFailure(t *testing.T) {
	t.Parallel()

	manifestPath, originalManifest, plan := setupPluginRemovalTestDir(t)

	err := applyPluginRemoval(
		plan,
		true,
		func() error {
			return os.WriteFile(manifestPath, []byte("{\"imports\":[]}\n"), 0o600)
		},
		func(parent, backup string, backupExists bool) error {
			if backupExists {
				_ = os.RemoveAll(backup)
			}

			return errTestFinalizeSync
		},
	)
	if !errors.Is(err, errTestFinalizeSync) {
		t.Fatalf("expected errTestFinalizeSync, got %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(data) == string(originalManifest) {
		t.Fatal("manifest regained dangling import after finalization failure")
	}
}

func testRemovalBackupFailure(t *testing.T) {
	t.Parallel()

	manifestPath, originalManifest, plan := setupPluginRemovalTestDir(t)

	var retainedBackup string

	err := applyPluginRemoval(
		plan,
		true,
		func() error {
			return os.WriteFile(manifestPath, []byte("{\"imports\":[]}\n"), 0o600)
		},
		func(parent, backup string, backupExists bool) error {
			retainedBackup = backup
			return errTestBackupDeletion
		},
	)
	if !errors.Is(err, errTestBackupDeletion) {
		t.Fatalf("expected errTestBackupDeletion, got %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(data) == string(originalManifest) {
		t.Fatal("manifest regained dangling import after pre-deletion finalization failure")
	}

	if _, err := os.Stat(retainedBackup); err != nil {
		t.Fatalf("retained backup path %s is missing: %v", retainedBackup, err)
	}
}

func TestPluginRemovalFinalizationFailureDoesNotRegainDanglingManifest(t *testing.T) {
	t.Parallel()

	t.Run("sync failure after backup deletion", testRemovalSyncFailure)

	t.Run("backup deletion failure", testRemovalBackupFailure)
}

func TestRemoveAlsoRemovesManagedShimFallback(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	state := t.TempDir()
	t.Setenv(registry.StateDirEnv, state)

	target := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}

	installed, err := Run(
		t.Context(),
		Options{
			Harness:      registry.Harness("codex"),
			Binary:       testInstallBinary,
			TargetBinary: target,
			UseShim:      true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(installed.Path); err != nil {
		t.Fatalf("managed shim missing after install: %v", err)
	}

	status, err := Inspect(t.Context(), registry.Harness("codex"), testInstallBinary)
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("shim status = %+v, %v", status, err)
	}

	removed, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("codex"), Binary: testInstallBinary},
	)
	if err != nil {
		t.Fatal(err)
	}

	if !removed.Changed || removed.Path != installed.Path {
		t.Fatalf("shim removal did not report a change: %+v", removed)
	}

	if _, err := os.Stat(installed.Path); !os.IsNotExist(err) {
		t.Fatalf("managed shim remains after removal: %v", err)
	}
}

func TestInspectDetectsAndInstallRepairsMissingPluginImport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".gemini", "config")

	if _, err := Run(
		t.Context(),
		Options{Harness: registry.Harness("agy"), Binary: testInstallBinary},
	); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(dir, agyImportManifestName)
	if err := os.WriteFile(manifestPath, []byte("{\n  \"imports\": []\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err := Inspect(t.Context(), registry.Harness("agy"), testInstallBinary)
	if err != nil || status.Status != ArtifactPartial {
		t.Fatalf("missing import status = %+v, %v", status, err)
	}

	repaired, err := Run(
		t.Context(),
		Options{Harness: registry.Harness("agy"), Binary: testInstallBinary},
	)
	if err != nil || !repaired.Changed {
		t.Fatalf("repair install = %+v, %v", repaired, err)
	}

	status, err = Inspect(t.Context(), registry.Harness("agy"), testInstallBinary)
	if err != nil || status.Status != ArtifactCurrent {
		t.Fatalf("repaired import status = %+v, %v", status, err)
	}
}

func TestRemoveRefusesUnmarkedFileWithReporterFlag(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv(registry.StateDirEnv, t.TempDir())

	path := filepath.Join(dir, "extensions", piExtensionName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	content := "#!/bin/sh\nexec aht report session-start --reporter mine\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	status, err := Inspect(t.Context(), registry.Harness("pi"), testInstallBinary)
	if err != nil || status.Status != ArtifactForeign {
		t.Fatalf("unmarked reporter file status = %+v, %v", status, err)
	}

	if _, err := Remove(
		t.Context(),
		Options{Harness: registry.Harness("pi"), Binary: testInstallBinary},
	); !errors.Is(err, errForeignFile) {
		t.Fatalf("removal error = %v, want errForeignFile", err)
	}

	data, err := os.ReadFile(path)
	if err != nil || string(data) != content {
		t.Fatalf("user file changed: %q, %v", data, err)
	}
}
