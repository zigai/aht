package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/pkg/manage"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestIntegrationsInstallRejectsTargetBinaryWithoutShim(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"manage", "integrations", "install", "codex", "--target-binary", "/bin/codex"}} {
		if err := runTestCLI(
			context.Background(),
			args,
			&bytes.Buffer{},
			&bytes.Buffer{},
		); !errors.Is(
			err,
			errTargetBinaryNeedsShim,
		) {
			t.Errorf("%v target binary error = %v", args, err)
		}
	}

	for _, args := range [][]string{
		{
			"manage",
			"integrations",
			"install",
			"all",
			"--shim",
			"--target-binary",
			"/bin/agent",
		},
	} {
		if err := runTestCLI(
			context.Background(),
			args,
			&bytes.Buffer{},
			&bytes.Buffer{},
		); !errors.Is(
			err,
			errTargetBinaryWithAll,
		) {
			t.Errorf("%v all target binary error = %v", args, err)
		}
	}
}

func TestIntegrationsInstallStatusRemoveRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))

	var stdout bytes.Buffer
	if err := runTestCLI(
		context.Background(),
		[]string{"manage", "integrations", "install", "claude", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if strings.HasPrefix(strings.TrimSpace(stdout.String()), "{") ||
		!strings.Contains(stdout.String(), "Agent") ||
		!strings.Contains(stdout.String(), "claude") {
		t.Fatalf("install output = %q", stdout.String())
	}

	stdout.Reset()

	if err := runTestCLI(
		context.Background(),
		[]string{"manage", "integrations", "status", "claude", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout.String(), "current") {
		t.Fatalf("status output = %q", stdout.String())
	}

	stdout.Reset()

	if err := runTestCLI(
		context.Background(),
		[]string{"--json", "manage", "integrations", "status", "claude", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	var statuses []map[string]any
	if err := json.Unmarshal(
		stdout.Bytes(),
		&statuses,
	); err != nil || len(statuses) != 1 ||
		statuses[0]["status"] != "current" {
		t.Fatalf("integration status JSON = %q, %v", stdout.String(), err)
	}

	stdout.Reset()

	if err := runTestCLI(
		context.Background(),
		[]string{"manage", "integrations", "remove", "claude"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout.String(), "removed") {
		t.Fatalf("remove output = %q", stdout.String())
	}

	stdout.Reset()

	if err := runTestCLI(
		context.Background(),
		[]string{"manage", "integrations", "status", "claude"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout.String(), "missing") {
		t.Fatalf("removed integration status = %q", stdout.String())
	}
}

func TestCodexInstallFailsWhenNativeCLIIsMissing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))
	t.Setenv("PATH", t.TempDir())

	var stdout bytes.Buffer

	err := runTestCLI(
		t.Context(),
		[]string{"manage", "integrations", "install", "codex", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	)

	var missingCLI *exec.Error
	if !errors.As(err, &missingCLI) || missingCLI.Name != "codex" {
		t.Fatalf("install error = %v, want missing Codex executable", err)
	}
}

func TestIntegrationsInstallShowsGeneratedContentOnlyWhenRequested(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))
	t.Setenv("PATH", t.TempDir())

	var concise bytes.Buffer
	if err := runTestCLI(
		context.Background(),
		[]string{"manage", "integrations", "install", "codex", "--binary", "/bin/aht", "--dry-run"},
		&concise,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(concise.String(), `"hooks":`) ||
		!strings.Contains(concise.String(), "dry run") {
		t.Fatalf("concise install output = %q", concise.String())
	}

	var detailed bytes.Buffer
	if err := runTestCLI(
		context.Background(),
		[]string{
			"manage",
			"integrations",
			"install",
			"codex",
			"--binary",
			"/bin/aht",
			"--dry-run",
			"--show-content",
		},
		&detailed,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(detailed.String(), "codex generated content:") ||
		!strings.Contains(detailed.String(), `"hooks":`) {
		t.Fatalf("detailed install output omitted generated content: %q", detailed.String())
	}

	var machine bytes.Buffer
	if err := runTestCLI(
		context.Background(),
		[]string{
			"--json",
			"manage",
			"integrations",
			"install",
			"codex",
			"--binary",
			"/bin/aht",
			"--dry-run",
			"--show-content",
		},
		&machine,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	var results []map[string]any
	if err := json.Unmarshal(machine.Bytes(), &results); err != nil || len(results) != 1 {
		t.Fatalf("install JSON is not an array: %q, %v", machine.String(), err)
	}
}

func TestAgentSelectionSupportsMultipleDeduplicatedAgentsAndAll(t *testing.T) {
	t.Parallel()

	selected, err := selectedHarnesses([]string{"codex", "claude", "codex"}, false)
	if err != nil || len(selected) != 2 || selected[0] != registry.Harness("codex") ||
		selected[1] != registry.Harness("claude") {
		t.Fatalf("selected agents = %v, %v", selected, err)
	}

	selected, err = selectedHarnesses([]string{"all"}, false)
	if err != nil || len(selected) == 0 {
		t.Fatalf("all agents = %v, %v", selected, err)
	}

	if _, err := selectedHarnesses(
		[]string{"all", "codex"},
		false,
	); !errors.Is(
		err,
		errAllWithHarnesses,
	) {
		t.Fatalf("mixed all selection error = %v", err)
	}
}

func TestSetupRejectsBrokenConfigBeforeInstalling(t *testing.T) {
	store := prepareDoctorEnvironment(t)

	path := filepath.Join(filepath.Dir(store), "config.toml")
	t.Setenv("AHT_CONFIG", path)

	if err := os.WriteFile(path, []byte("[broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	code := executeCLI(
		t.Context(),
		[]string{"--store", store, "manage", "setup", "codex", "--binary", "/bin/aht"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if code != exitCodeUsage {
		t.Fatalf("exit = %d, stderr = %s", code, &stderr)
	}

	if _, err := os.Stat(
		filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json"),
	); !os.IsNotExist(
		err,
	) {
		t.Fatalf("setup installed hooks before rejecting the config: %v", err)
	}
}

func TestSetupDryRunCombinesIntegrationAndTracker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))

	var stdout bytes.Buffer
	if err := runTestCLI(
		context.Background(),
		[]string{
			"--store",
			filepath.Join(home, "sessions.json"),
			"manage",
			"setup",
			"codex",
			"--binary",
			"/bin/aht",
			"--dry-run",
		},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout.String(), "codex") ||
		!strings.Contains(stdout.String(), "tracker:") ||
		strings.HasPrefix(strings.TrimSpace(stdout.String()), "{") {
		t.Fatalf("setup output = %q", stdout.String())
	}

	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("setup dry run wrote integration: %v", err)
	}

	stdout.Reset()

	if err := runTestCLI(
		context.Background(),
		[]string{
			"--store",
			filepath.Join(home, "sessions.json"),
			"--json",
			"manage",
			"setup",
			"codex",
			"--binary",
			"/bin/aht",
			"--dry-run",
		},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatal(err)
	}

	var result setupResult
	if err := json.Unmarshal(
		stdout.Bytes(),
		&result,
	); err != nil || len(result.Integrations) != 1 ||
		result.Tracker.Manager == "" {
		t.Fatalf("setup JSON = %q, %v", stdout.String(), err)
	}
}

func TestSetupEnablesTrackerWhenIntegrationFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))

	binDir := t.TempDir()
	for _, executable := range []string{"systemctl", "launchctl"} {
		path := filepath.Join(binDir, executable)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
			t.Fatalf("writing fake %s: %v", executable, err)
		}

		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatalf("making fake %s executable: %v", executable, err)
		}
	}

	t.Setenv("PATH", binDir)

	var stdout bytes.Buffer

	err := runTestCLI(
		context.Background(),
		[]string{
			"--store",
			filepath.Join(home, "sessions.json"),
			"manage",
			"setup",
			"openclaw",
			"--binary",
			"/bin/aht",
		},
		&stdout,
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), "OpenClaw CLI is required") {
		t.Fatalf("setup error = %v, want missing OpenClaw CLI", err)
	}

	if !strings.Contains(stdout.String(), "tracker: installed") {
		t.Fatalf("setup did not continue to tracker after integration failure: %q", stdout.String())
	}
}

func TestWriteIntegrationResultsRendersFullPathsWithoutWrapping(t *testing.T) {
	var stdout bytes.Buffer

	app := &application{stdout: &stdout}

	results := []manage.IntegrationResult{
		{
			Harness: "grok",
			Changed: false,
			Path:    "/home/user/.grok/hooks/aht-state.json",
			Message: "already installed",
		},
		{
			Harness: "openclaw",
			Changed: false,
			Path:    "/home/user/.local/state/aht/integrations/openclaw/aht-state",
			Message: "already installed",
		},
	}
	if err := app.writeIntegrationResults(results, false); err != nil {
		t.Fatal(err)
	}

	output := stdout.String()
	if !strings.Contains(output, "/home/user/.grok/hooks/aht-state.json") {
		t.Fatalf("output wrapped or truncated grok path:\n%s", output)
	}

	if !strings.Contains(output, "/home/user/.local/state/aht/integrations/openclaw/aht-state") {
		t.Fatalf("output wrapped or truncated openclaw path:\n%s", output)
	}

	if !strings.Contains(output, "already installed") {
		t.Fatalf("output missing 'already installed':\n%s", output)
	}

	if strings.Contains(output, "grok hooks already installed") ||
		strings.Contains(output, "OpenClaw plugin already installed") {
		t.Fatalf("output repeats harness name when already installed:\n%s", output)
	}

	if strings.Contains(output, "restart the harness") {
		t.Fatalf(
			"output unexpectedly contains restart instructions for unchanged plugin:\n%s",
			output,
		)
	}

	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "on" || trimmed == "e" || trimmed == "-state.ts" {
			t.Fatalf("found fragmented path line %q in output:\n%s", trimmed, output)
		}
	}
}

func TestWriteIntegrationResultsAlreadyInstalledDoesNotRepeatHarnessName(t *testing.T) {
	var stdout bytes.Buffer

	app := &application{stdout: &stdout}

	results := []manage.IntegrationResult{
		{
			Harness: "cline",
			Changed: false,
			Path:    "/home/user/.cline/plugins/aht-state",
			Message: "already installed",
		},
		{
			Harness: "omp",
			Changed: false,
			Path:    "/home/user/.omp/agent/extensions/aht-state.ts",
			Message: "already installed",
		},
		{
			Harness: "openclaw",
			Changed: false,
			Path:    "/home/user/.local/state/aht/integrations/openclaw/aht-state",
			Message: "already installed",
		},
		{
			Harness: "hermes",
			Changed: false,
			Path:    "/home/user/.hermes/plugins/aht-state",
			Message: "already installed",
		},
		{
			Harness: "claude",
			Changed: true,
			Path:    "/home/user/.claude/settings.json",
			Message: "claude hooks installed",
		},
	}
	if err := app.writeIntegrationResults(results, false); err != nil {
		t.Fatal(err)
	}

	output := stdout.String()
	for row := range strings.SplitSeq(output, "\n") {
		if strings.Contains(row, "cline") || strings.Contains(row, "omp") ||
			strings.Contains(row, "openclaw") ||
			strings.Contains(row, "hermes") {
			if !strings.Contains(row, "already installed") {
				t.Errorf("expected row to say 'already installed': %q", row)
			}

			if strings.Contains(row, "plugin already installed") ||
				strings.Contains(row, "extension already installed") {
				t.Errorf("row repeats plugin/extension label: %q", row)
			}
		}
	}
}

func TestSetupReportsTrackerFailureInTextAndJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(registry.StateDirEnv, filepath.Join(home, "state"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))

	binDir := t.TempDir()
	for _, executable := range []string{"systemctl", "launchctl"} {
		path := filepath.Join(binDir, executable)

		script := "#!/bin/sh\necho 'service manager offline' >&2\nexit 1\n"
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatalf("writing fake %s: %v", executable, err)
		}
	}

	t.Setenv("PATH", binDir)

	store := filepath.Join(home, "sessions.json")

	var stdout bytes.Buffer

	err := runTestCLI(
		t.Context(),
		[]string{"--store", store, "manage", "setup", "claude", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	)
	if err == nil {
		t.Fatal("expected tracker failure to return an error")
	}

	text := stdout.String()
	if !strings.Contains(text, "tracker: ") || strings.Contains(text, "tracker: \n") {
		t.Fatalf("setup text output left tracker error blank:\n%s", text)
	}

	if strings.Contains(text, "next: aht list") {
		t.Fatalf("setup text output advertised next: aht list after tracker failure:\n%s", text)
	}

	stdout.Reset()

	err = runTestCLI(
		t.Context(),
		[]string{"--store", store, "--json", "manage", "setup", "claude", "--binary", "/bin/aht"},
		&stdout,
		&bytes.Buffer{},
	)
	if err == nil {
		t.Fatal("expected JSON setup with tracker failure to return an error")
	}

	var result setupResult
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &result); unmarshalErr != nil {
		t.Fatalf("decode setup JSON: %v\nstdout:\n%s", unmarshalErr, stdout.String())
	}

	if result.TrackerError == "" {
		t.Fatalf("setup JSON omitted tracker_error: %s", stdout.String())
	}
}
