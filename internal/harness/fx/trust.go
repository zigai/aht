package fx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
)

const (
	hookCommandTimeout = 10 * time.Second
	hookOutputLimit    = 1 << 20
	privateFileMode    = 0o600
	privateDirMode     = 0o700
	fxHookExtraEnv     = 2
)

var (
	errHookDiscovery  = errors.New("missing installed aht hooks in fx discovery")
	errHookTrust      = errors.New("aht hooks remain untrusted in fx")
	errSettingsShape  = errors.New("fx settings.json has unexpected shape")
	errHookTrustState = errors.New("fx hook trust file was refused")
)

type hookTrust struct {
	home  string
	path  string
	hooks []harness.CommandHookInstallSpec
}

type hookListResponse struct {
	Enabled      bool              `json:"enabled"`
	TrustRefused bool              `json:"trust_refused"`
	Hooks        []hookListEntry   `json:"hooks"`
	Problems     []hookListProblem `json:"problems"`
}

type hookListEntry struct {
	Event   string `json:"event"`
	Command string `json:"command"`
	Layer   string `json:"layer"`
	File    string `json:"file"`
	Status  string `json:"status"`
}

type hookListProblem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type limitedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (trust hookTrust) Install(ctx context.Context) error {
	if err := ensureExperimentalHooksEnabled(trust.home); err != nil {
		return err
	}

	if _, err := runFxHookCommand(ctx, trust.home, "trust", "--json"); err != nil {
		return fmt.Errorf("trusting fx hooks: %w", err)
	}

	trusted, complete, err := trust.check(ctx)
	if err != nil {
		return err
	}

	if !complete {
		return errHookDiscovery
	}

	if !trusted {
		return errHookTrust
	}

	return nil
}

func (trust hookTrust) Inspect(ctx context.Context) (bool, error) {
	trusted, complete, err := trust.check(ctx)
	return trusted && complete, err
}

func (trust hookTrust) check(ctx context.Context) (bool, bool, error) {
	output, err := runFxHookCommand(ctx, trust.home, "list", "--json")
	if err != nil {
		return false, false, err
	}

	var response hookListResponse
	if err := json.Unmarshal(bytes.TrimSpace(output), &response); err != nil {
		return false, false, fmt.Errorf("decoding fx hook list: %w", err)
	}

	if response.TrustRefused {
		return false, false, errHookTrustState
	}

	if !response.Enabled {
		return false, true, nil
	}

	absPath, err := filepath.Abs(trust.path)
	if err != nil {
		return false, false, fmt.Errorf("resolving fx hooks path: %w", err)
	}

	trusted, complete := evaluateProfileHooks(response.Hooks, absPath, trust.hooks)

	return trusted, complete, nil
}

func evaluateProfileHooks(
	entries []hookListEntry,
	absPath string,
	specs []harness.CommandHookInstallSpec,
) (bool, bool) {
	expected := make(map[string]bool, len(specs))
	for _, spec := range specs {
		expected[spec.Command] = false
	}

	allTrusted := true

	for _, entry := range entries {
		if entry.Layer != "profile" || entry.File != absPath {
			continue
		}

		if _, want := expected[entry.Command]; !want {
			continue
		}

		if entry.Status != "trusted" {
			allTrusted = false
		}

		expected[entry.Command] = true
	}

	for _, found := range expected {
		if !found {
			return false, false
		}
	}

	return allTrusted, true
}

func (fxHarness) InstallNextStep(_ bool, _ bool) string {
	return ""
}

func (fxHarness) StatusNextStep(_ bool, stale bool) string {
	if stale {
		return "run aht manage integrations install fx to enable and trust aht's hooks"
	}

	return ""
}

func ensureExperimentalHooksEnabled(home string) error {
	settingsPath := filepath.Join(home, "settings.json")

	settings, err := readSettingsObject(settingsPath)
	if err != nil {
		return err
	}

	experimental := make(map[string]any)

	if raw, ok := settings["experimental"]; ok && raw != nil {
		object, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: experimental is %T", errSettingsShape, raw)
		}

		experimental = object
	}

	if enabled, ok := experimental["hooks"].(bool); ok && enabled {
		return nil
	}

	experimental["hooks"] = true
	settings["experimental"] = experimental

	return writeSettingsObject(home, settingsPath, settings)
}

func readSettingsObject(settingsPath string) (map[string]any, error) {
	settings := make(map[string]any)

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return settings, nil
		}

		return nil, fmt.Errorf("reading %s: %w", settingsPath, err)
	}

	if len(bytes.TrimSpace(data)) == 0 {
		return settings, nil
	}

	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", settingsPath, err)
	}

	return settings, nil
}

func writeSettingsObject(home string, settingsPath string, settings map[string]any) error {
	encoded, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", settingsPath, err)
	}

	encoded = append(encoded, '\n')

	if err := os.MkdirAll(home, privateDirMode); err != nil {
		return fmt.Errorf("creating %s: %w", home, err)
	}

	tempPath := settingsPath + ".aht-tmp"
	if err := os.WriteFile(tempPath, encoded, privateFileMode); err != nil {
		return fmt.Errorf("writing %s: %w", settingsPath, err)
	}

	if err := os.Rename(tempPath, settingsPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("replacing %s: %w", settingsPath, err)
	}

	return nil
}

func runFxHookCommand(ctx context.Context, home string, args ...string) ([]byte, error) {
	executable, err := exec.LookPath(fxCommand)
	if err != nil {
		return nil, harness.CommandMissing(fxCommand)
	}

	absHome, err := filepath.Abs(home)
	if err != nil {
		return nil, fmt.Errorf("resolving fx home: %w", err)
	}

	// Run inside an empty temporary directory so `fx hook trust` only approves
	// the profile hooks file and never approves any project folder or `.mcp.json`.
	workspace, err := os.MkdirTemp("", "aht-fx-trust-*")
	if err != nil {
		return nil, fmt.Errorf("creating temporary workspace for fx hook: %w", err)
	}

	defer func() { _ = os.RemoveAll(workspace) }()

	cmdCtx, cancel := context.WithTimeout(ctx, hookCommandTimeout)
	defer cancel()

	fullArgs := append([]string{"hook"}, args...)
	cmd := exec.CommandContext(cmdCtx, executable, fullArgs...)
	cmd.Dir = workspace
	cmd.Env = fxHookEnv(absHome)

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &limitedWriter{buf: &stdout, limit: hookOutputLimit}
	cmd.Stderr = &limitedWriter{buf: &stderr, limit: hookOutputLimit}

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}

		if detail != "" {
			return nil, fmt.Errorf("fx hook %s: %w: %s", strings.Join(args, " "), err, detail)
		}

		return nil, fmt.Errorf("fx hook %s: %w", strings.Join(args, " "), err)
	}

	return stdout.Bytes(), nil
}

func fxHookEnv(fxHomePath string) []string {
	env := make([]string, 0, len(os.Environ())+fxHookExtraEnv)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "FX_HOME", "AI_AGENT", "FX_AUTO_UPGRADE":
			continue
		default:
			env = append(env, entry)
		}
	}

	return append(env, "FX_HOME="+fxHomePath, "FX_AUTO_UPGRADE=0")
}

func (writer *limitedWriter) Write(data []byte) (int, error) {
	remaining := writer.limit - writer.buf.Len()
	if remaining > 0 {
		if len(data) > remaining {
			_, _ = writer.buf.Write(data[:remaining])
		} else {
			_, _ = writer.buf.Write(data)
		}
	}

	return len(data), nil
}
