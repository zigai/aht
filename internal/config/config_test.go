package config

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/zigai/strata"
)

var updateSchema = flag.Bool("update-schema", false, "rewrite schema.json from Config")

func TestSchemaMatchesConfig(t *testing.T) {
	generated, err := strata.Schema[Config](
		strata.WithSchemaID("https://aht.dev/schema/config.json"),
		strata.WithSchemaTitle("AHT Configuration"),
		strata.WithSchemaComments("github.com/zigai/aht/v2/internal/config", "."),
	)
	if err != nil {
		t.Fatal(err)
	}

	generated = append(generated, '\n')
	if *updateSchema {
		if err := os.WriteFile("schema.json", generated, 0o600); err != nil {
			t.Fatal(err)
		}

		return
	}

	if !bytes.Equal(generated, Schema) {
		t.Fatal(
			"schema.json is stale; run go test ./internal/config -run TestSchemaMatchesConfig -update-schema",
		)
	}
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		input    string
		expected time.Duration
		wantErr  bool
		errSub   string
	}{
		{input: "", expected: 0},
		{input: "0s", expected: 0},
		{input: "10s", expected: 10 * time.Second},
		{input: "5m", expected: 5 * time.Minute},
		{input: "24h", expected: 24 * time.Hour},
		{input: "1d", expected: 24 * time.Hour},
		{input: "7d", expected: 7 * 24 * time.Hour},
		{input: "14D", expected: 14 * 24 * time.Hour},
		{input: "7", wantErr: true, errSub: "missing unit suffix"},
		{input: "invalid", wantErr: true},
		{input: "-1d", expected: -24 * time.Hour},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseDuration(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseDuration(%q) expected error, got nil", tc.input)
				}

				if tc.errSub != "" && !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf(
						"ParseDuration(%q) error %q does not contain %q",
						tc.input,
						err.Error(),
						tc.errSub,
					)
				}

				return
			}

			if err != nil {
				t.Fatalf("ParseDuration(%q) unexpected error: %v", tc.input, err)
			}

			if got != tc.expected {
				t.Fatalf("ParseDuration(%q) = %v, want %v", tc.input, got, tc.expected)
			}
		})
	}
}

func isolateConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv(PathEnv, "")
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(t.TempDir(), "system"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "user"))
}

func TestLoadMissingDefaultFile(t *testing.T) {
	isolateConfigEnv(t)
	tempDir := t.TempDir()
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(tempDir, "system"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tempDir, "user"))

	cfg, resolved, err := load("")
	if err != nil {
		t.Fatalf("Load(\"\") with missing default file returned unexpected error: %v", err)
	}

	if want := DefaultPath(); resolved != want {
		t.Fatalf("expected resolved path %q, got %q", want, resolved)
	}

	if cfg.UI.DefaultPresence != "all" || cfg.UI.Sort != "updated" {
		t.Fatalf("expected default config with presence 'all' and sort 'updated', got %+v", cfg)
	}
}

func TestLoadEnvMissingFile(t *testing.T) {
	isolateConfigEnv(t)
	nonExistentPath := filepath.Join(t.TempDir(), "does-not-exist.toml")
	t.Setenv(PathEnv, nonExistentPath)

	_, _, err := load("")
	if !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("Load(\"\") with missing %s error = %v, want ErrConfigNotFound", PathEnv, err)
	}
}

func TestLoadExplicitMissingFile(t *testing.T) {
	isolateConfigEnv(t)
	tempDir := t.TempDir()
	nonExistentPath := filepath.Join(tempDir, "missing.toml")

	_, _, err := load(nonExistentPath)
	if err == nil {
		t.Fatal("Load with explicit missing file expected error, got nil")
	}

	if !strings.Contains(err.Error(), "config file not found") {
		t.Fatalf("error %q does not contain 'config file not found'", err.Error())
	}
}

func TestLoadValidFullTOML(t *testing.T) {
	isolateConfigEnv(t)

	content := `
[ui]
default_presence = "live"
sort = "created"
sort_desc = true
absolute_time = true
time_format = "absolute"

[retention]
tombstone_ttl = "30m"

[filter]
ignore_harnesses = ["copilot", "gemini"]
ignore_paths = ["/tmp/*", "**/node_modules/**"]

[tracker]
interval = "5s"
grace_period = "15s"
quiet = true

[detection]
manifests_dir = "/custom/manifests"
screen_inspection = false
`
	tempDir := t.TempDir()

	configPath := filepath.Join(tempDir, "config.toml")
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, resolved, err := load(configPath)
	if err != nil {
		t.Fatalf("Load valid config failed: %v", err)
	}

	if resolved != configPath {
		t.Fatalf("resolved path %q != %q", resolved, configPath)
	}

	if cfg.UI.DefaultPresence != "live" {
		t.Errorf("UI.DefaultPresence = %q, want 'live'", cfg.UI.DefaultPresence)
	}

	if cfg.UI.Sort != "created" {
		t.Errorf("UI.Sort = %q, want 'created'", cfg.UI.Sort)
	}

	if cfg.UI.SortDesc == nil || !*cfg.UI.SortDesc {
		t.Errorf("UI.SortDesc = %v, want true", cfg.UI.SortDesc)
	}

	if cfg.UI.AbsoluteTime == nil || !*cfg.UI.AbsoluteTime {
		t.Errorf("UI.AbsoluteTime = %v, want true", cfg.UI.AbsoluteTime)
	}

	if cfg.UI.TimeFormat != "absolute" {
		t.Errorf("UI.TimeFormat = %q, want 'absolute'", cfg.UI.TimeFormat)
	}

	if cfg.Retention.TombstoneTTL != "30m" {
		t.Errorf("Retention.TombstoneTTL = %q, want '30m'", cfg.Retention.TombstoneTTL)
	}

	if len(cfg.Filter.IgnoreHarnesses) != 2 || cfg.Filter.IgnoreHarnesses[0] != "copilot" ||
		cfg.Filter.IgnoreHarnesses[1] != "gemini" {
		t.Errorf(
			"Filter.IgnoreHarnesses = %v, want ['copilot', 'gemini']",
			cfg.Filter.IgnoreHarnesses,
		)
	}

	if len(cfg.Filter.IgnorePaths) != 2 || cfg.Filter.IgnorePaths[0] != "/tmp/*" {
		t.Errorf("Filter.IgnorePaths = %v", cfg.Filter.IgnorePaths)
	}

	if cfg.Tracker.Interval != "5s" {
		t.Errorf("Tracker.Interval = %q, want '5s'", cfg.Tracker.Interval)
	}

	if cfg.Tracker.GracePeriod != "15s" {
		t.Errorf("Tracker.GracePeriod = %q, want '15s'", cfg.Tracker.GracePeriod)
	}

	if cfg.Tracker.Quiet == nil || !*cfg.Tracker.Quiet {
		t.Errorf("Tracker.Quiet = %v, want true", cfg.Tracker.Quiet)
	}

	if cfg.Detection.ManifestsDir != "/custom/manifests" {
		t.Errorf(
			"Detection.ManifestsDir = %q, want '/custom/manifests'",
			cfg.Detection.ManifestsDir,
		)
	}

	if cfg.Detection.ScreenInspection == nil || *cfg.Detection.ScreenInspection {
		t.Errorf("Detection.ScreenInspection = %v, want false", cfg.Detection.ScreenInspection)
	}
}

func TestLoadUnknownField(t *testing.T) {
	isolateConfigEnv(t)

	content := `
[ui]
unknown_setting = "invalid"
`
	tempDir := t.TempDir()

	configPath := filepath.Join(tempDir, "config.toml")
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err := load(configPath)
	if err == nil {
		t.Fatal("Load with unknown field expected error, got nil")
	}

	if !strings.Contains(err.Error(), "unused") &&
		!strings.Contains(err.Error(), "unknown_setting") {
		t.Fatalf("expected unused/unknown field error, got: %v", err)
	}
}

func TestLoadSyntaxError(t *testing.T) {
	isolateConfigEnv(t)

	content := `
[ui
broken toml syntax
`
	tempDir := t.TempDir()

	configPath := filepath.Join(tempDir, "config.toml")
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err := load(configPath)
	if err == nil {
		t.Fatal("Load with syntax error expected error, got nil")
	}

	if !strings.Contains(err.Error(), "failed to parse config file") {
		t.Fatalf("expected parse error, got: %v", err)
	}
}

func TestValidationErrors(t *testing.T) {
	isolateConfigEnv(t)

	tests := []struct {
		name   string
		toml   string
		errSub string
		key    string
		cause  error
	}{
		{
			name: "invalid presence",
			toml: `[ui]
default_presence = "bogus"`,
			errSub: "invalid ui.default_presence",
			key:    "ui.default_presence",
			cause:  ErrInvalidPresence,
		},
		{
			name: "invalid sort",
			toml: `[ui]
sort = "nonexistent"`,
			errSub: "invalid ui.sort",
			key:    "ui.sort",
			cause:  ErrInvalidSort,
		},
		{
			name: "invalid time format",
			toml: `[ui]
time_format = "rfc3339"`,
			errSub: "invalid ui.time_format",
			key:    "ui.time_format",
			cause:  ErrInvalidTimeFormat,
		},
		{
			name: "negative tombstone ttl",
			toml: `[retention]
tombstone_ttl = "-5s"`,
			errSub: "retention.tombstone_ttl must be positive",
			key:    "retention.tombstone_ttl",
			cause:  ErrNonPositiveTTL,
		},
		{
			name: "zero tombstone ttl",
			toml: `[retention]
tombstone_ttl = "0s"`,
			errSub: "retention.tombstone_ttl must be positive",
			key:    "retention.tombstone_ttl",
			cause:  ErrNonPositiveTTL,
		},
		{
			name: "invalid tombstone ttl unit",
			toml: `[retention]
tombstone_ttl = "10"`,
			errSub: "missing unit suffix",
			key:    "retention.tombstone_ttl",
			cause:  ErrMissingUnitSuffix,
		},
		{
			name: "negative tracker interval",
			toml: `[tracker]
interval = "-1s"`,
			errSub: "tracker.interval must be positive",
			key:    "tracker.interval",
			cause:  ErrNonPositiveInterval,
		},
		{
			name: "zero tracker interval",
			toml: `[tracker]
interval = "0s"`,
			errSub: "tracker.interval must be positive",
			key:    "tracker.interval",
			cause:  ErrNonPositiveInterval,
		},
		{
			name: "negative grace period",
			toml: `[tracker]
grace_period = "-10s"`,
			errSub: "tracker.grace_period must be non-negative",
			key:    "tracker.grace_period",
			cause:  ErrNegativeGracePeriod,
		},
		{
			name: "invalid tracker interval",
			toml: `[tracker]
interval = "bogus"`,
			errSub: "invalid tracker.interval",
			key:    "tracker.interval",
			cause:  ErrInvalidDuration,
		},
		{
			name: "invalid grace period",
			toml: `[tracker]
grace_period = "bogus"`,
			errSub: "invalid tracker.grace_period",
			key:    "tracker.grace_period",
			cause:  ErrInvalidDuration,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()

			configPath := filepath.Join(tempDir, "config.toml")
			if err := os.WriteFile(configPath, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}

			_, _, err := load(configPath)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errSub)
			}

			if !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.errSub)
			}

			if !errors.Is(err, tc.cause) {
				t.Errorf("error %v does not wrap %v", err, tc.cause)
			}

			configErr, ok := errors.AsType[*strata.ConfigError](err)
			if !ok {
				t.Fatalf("expected strata.ConfigError, got %T: %v", err, err)
			}

			if configErr.Key != tc.key || configErr.Origin.Source != strata.SourceFile ||
				configErr.Origin.Path != configPath {
				t.Errorf("config error lost source: %+v", configErr)
			}
		})
	}
}

func TestSettingsEnvironmentLayer(t *testing.T) {
	dir := t.TempDir()
	userDir := filepath.Join(dir, "user", "aht")

	t.Setenv(PathEnv, "")
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(dir, "system"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "user"))
	t.Setenv("APPDATA", filepath.Join(dir, "user"))
	t.Setenv("AHT_UI_SORT", "created")

	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(userDir, "config.toml"),
		[]byte("[ui]\ndefault_presence = 'gone'\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cfg, meta, _, err := Load(Options{})
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "created" || cfg.UI.DefaultPresence != "gone" {
		t.Fatalf("layered config = %+v", cfg.UI)
	}

	if origin, ok := meta.Where(
		"ui.sort",
	); !ok || origin.Source != strata.SourceEnv ||
		origin.Path != "AHT_UI_SORT" {
		t.Fatalf("environment origin = %+v, found %t", origin, ok)
	}

	cfg, _, err = loadConfig(Options{NoConfig: true})
	if err != nil || cfg.UI.Sort != "created" || cfg.UI.DefaultPresence != "all" {
		t.Fatalf("no-config result = %+v, error = %v", cfg, err)
	}
}

func TestMaxFileSizeLimit(t *testing.T) {
	isolateConfigEnv(t)
	tempDir := t.TempDir()
	largeConfig := filepath.Join(tempDir, "large.toml")

	f, err := os.Create(largeConfig)
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1024*1024+10)
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()

		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err = load(largeConfig); !errors.Is(err, ErrConfigFileTooLarge) {
		t.Fatalf("Load large file error = %v, want ErrConfigFileTooLarge", err)
	}
}

func TestDefaultConfigTemplateMatchesDefaults(t *testing.T) {
	isolateConfigEnv(t)

	configPath := filepath.Join(t.TempDir(), "default_template.toml")
	if err := os.WriteFile(configPath, []byte(DefaultTemplate()), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, resolved, err := load(configPath)
	if err != nil {
		t.Fatalf("Load(defaultTemplate) failed: %v", err)
	}

	if resolved != configPath {
		t.Fatalf("expected resolved path %q, got %q", configPath, resolved)
	}

	if diff := cmp.Diff(Defaults(), cfg); diff != "" {
		t.Fatalf("default template differs from Defaults() (-defaults +template):\n%s", diff)
	}
}

func TestEnsureConfigFile(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "subdir", "config.toml")

	created, err := EnsureFile(configPath)
	if err != nil {
		t.Fatalf("EnsureFile failed: %v", err)
	}

	if !created {
		t.Fatal("expected created=true for new file")
	}

	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(content) != DefaultTemplate() {
		t.Fatalf("file content does not match template")
	}

	customContent := "# custom content"
	if err := os.WriteFile(configPath, []byte(customContent), 0o600); err != nil {
		t.Fatal(err)
	}

	created, err = EnsureFile(configPath)
	if err != nil {
		t.Fatalf("EnsureFile on existing file failed: %v", err)
	}

	if created {
		t.Fatal("expected created=false for existing file")
	}

	reRead, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(reRead) != customContent {
		t.Fatalf("existing file was overwritten: got %q, want %q", string(reRead), customContent)
	}

	if err := WriteFile(configPath); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	overwritten, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(overwritten) != DefaultTemplate() {
		t.Fatalf("expected DefaultTemplate after WriteFile")
	}

	dirPath := filepath.Join(tempDir, "directory")
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}

	_, err = EnsureFile(dirPath)
	if err == nil {
		t.Fatal("expected error when path is directory")
	}

	envPath := filepath.Join(tempDir, "env_config", "config.toml")
	t.Setenv(PathEnv, envPath)

	created, err = EnsureFile("")
	if err != nil {
		t.Fatalf("EnsureFile(\"\") failed: %v", err)
	}

	if !created {
		t.Fatal("expected created=true for env path")
	}

	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("file at envPath %s does not exist: %v", envPath, err)
	}
}

func TestSparseConfigPreservesDefaults(t *testing.T) {
	isolateConfigEnv(t)
	tempDir := t.TempDir()
	sparseConfig := filepath.Join(tempDir, "sparse.toml")

	content := `
[ui]
sort = "created"
`
	if err := os.WriteFile(sparseConfig, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := load(sparseConfig)
	if err != nil {
		t.Fatalf("Load sparse config failed: %v", err)
	}

	want := Defaults()

	want.UI.Sort = "created"
	if diff := cmp.Diff(want, cfg); diff != "" {
		t.Fatalf("sparse config (-want +got):\n%s", diff)
	}
}

func TestLoadWithOptionsFilePrecedence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("system/user config layering uses XDG directories on Unix")
	}

	dir := t.TempDir()
	sysDir := filepath.Join(dir, "system")
	userDir := filepath.Join(dir, "user")
	explicitPath := filepath.Join(dir, "config.toml")

	t.Setenv(PathEnv, "")
	t.Setenv("XDG_CONFIG_DIRS", sysDir)
	t.Setenv("XDG_CONFIG_HOME", userDir)

	for _, path := range []string{filepath.Join(sysDir, "aht"), filepath.Join(userDir, "aht")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(
		filepath.Join(sysDir, "aht", "config.toml"),
		[]byte("[ui]\ntime_format = 'iso8601'\nsort = 'updated'\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(userDir, "aht", "config.toml"),
		[]byte("[ui]\nsort = 'cwd'\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		explicitPath,
		[]byte("[ui]\ndefault_presence = 'live'\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cfg, meta, resolved, err := Load(Options{Path: explicitPath})
	if err != nil {
		t.Fatal(err)
	}

	if resolved != explicitPath || cfg.UI.Sort != "cwd" || cfg.UI.DefaultPresence != "live" ||
		cfg.UI.TimeFormat != "iso8601" {
		t.Fatalf("layers: path=%q, config=%+v", resolved, cfg.UI)
	}

	assertLayerOrigins(t, meta)
}

func assertLayerOrigins(t *testing.T, meta *strata.Metadata) {
	t.Helper()

	for _, tc := range []struct {
		key    string
		source strata.SourceKind
	}{
		{key: "ui.time_format", source: strata.SourceSystem},
		{key: "ui.sort", source: strata.SourceUser},
		{key: "ui.default_presence", source: strata.SourceFile},
	} {
		origin, ok := meta.Where(tc.key)
		if !ok || origin.Source != tc.source {
			t.Errorf("%s origin = %+v, found %t", tc.key, origin, ok)
		}
	}
}

func TestProjectFileRequiresExplicitPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(PathEnv, "")
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(dir, "system"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "user"))
	t.Chdir(dir)

	path := filepath.Join(dir, ".aht.toml")
	if err := os.WriteFile(path, []byte("[ui]\nsort = 'created'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, meta, _, err := Load(Options{})
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "updated" || len(meta.ActiveFiles()) != 0 {
		t.Fatalf(
			"implicit project file affected config: %+v, files = %v",
			cfg.UI,
			meta.ActiveFiles(),
		)
	}

	cfg, meta, resolved, err := Load(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "created" || resolved != path {
		t.Fatalf("explicit file: sort=%q, path=%q", cfg.UI.Sort, resolved)
	}

	if origin, ok := meta.Where("ui.sort"); !ok || origin.Source != strata.SourceFile {
		t.Fatalf("explicit origin = %+v, found %t", origin, ok)
	}
}

func TestLoadWithOptionsStdin(t *testing.T) {
	isolateConfigEnv(t)

	stdinContent := `
[ui]
sort = "activity"
default_presence = "unknown"
`

	cfg, resolved, err := loadConfig(Options{
		Path:  "-",
		Stdin: strings.NewReader(stdinContent),
	})
	if err != nil {
		t.Fatalf("LoadWithOptions stdin failed: %v", err)
	}

	if resolved != "-" {
		t.Errorf("expected resolved '-', got %q", resolved)
	}

	if cfg.UI.Sort != "activity" {
		t.Errorf("expected sort='activity', got %q", cfg.UI.Sort)
	}

	if cfg.UI.DefaultPresence != "unknown" {
		t.Errorf("expected default_presence='unknown', got %q", cfg.UI.DefaultPresence)
	}

	if cfg.Tracker.Interval != "300ms" {
		t.Errorf("expected tracker.interval='300ms', got %q", cfg.Tracker.Interval)
	}
}

func TestUserConfigDirAndDefaultPath(t *testing.T) {
	tempDir := t.TempDir()
	xdgDir := filepath.Join(tempDir, "xdg_config")
	homeDir := filepath.Join(tempDir, "home")

	t.Run("explicit AHT_CONFIG overrides default path", func(t *testing.T) {
		customPath := filepath.Join(tempDir, "custom", "config.toml")
		t.Setenv(PathEnv, customPath)
		t.Setenv("XDG_CONFIG_HOME", xdgDir)
		t.Setenv("HOME", homeDir)

		if got := DefaultPath(); got != customPath {
			t.Fatalf("DefaultPath() = %q, want %q", got, customPath)
		}
	})

	t.Run("XDG_CONFIG_HOME takes precedence when AHT_CONFIG unset", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("DefaultPath uses OS-native APPDATA via strata on Windows")
		}

		t.Setenv(PathEnv, "")
		t.Setenv("XDG_CONFIG_HOME", xdgDir)
		t.Setenv("HOME", homeDir)

		if got := UserConfigDir(); got != xdgDir {
			t.Fatalf("UserConfigDir() = %q, want %q", got, xdgDir)
		}

		expectedPath := filepath.Join(xdgDir, "aht", "config.toml")
		if got := DefaultPath(); got != expectedPath {
			t.Fatalf("DefaultPath() = %q, want %q", got, expectedPath)
		}
	})

	t.Run("existing user YAML is ignored", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("DefaultPath uses OS-native APPDATA via strata on Windows")
		}

		t.Setenv(PathEnv, "")
		t.Setenv("XDG_CONFIG_HOME", xdgDir)

		path := filepath.Join(xdgDir, "aht", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte("ui:\n  sort: created\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		expectedPath := filepath.Join(xdgDir, "aht", "config.toml")
		if got := DefaultPath(); got != expectedPath {
			t.Fatalf("DefaultPath() = %q, want %q", got, expectedPath)
		}
	})

	t.Run("HOME/.config is used when XDG_CONFIG_HOME is unset", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("DefaultPath uses OS-native APPDATA via strata on Windows")
		}

		t.Setenv(PathEnv, "")
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("HOME", homeDir)

		expectedDir := filepath.Join(homeDir, ".config")
		if got := UserConfigDir(); got != expectedDir {
			t.Fatalf("UserConfigDir() = %q, want %q", got, expectedDir)
		}

		expectedPath := filepath.Join(homeDir, ".config", "aht", "config.toml")
		if got := DefaultPath(); got != expectedPath {
			t.Fatalf("DefaultPath() = %q, want %q", got, expectedPath)
		}
	})
}

func TestOnlyTOMLConfigFiles(t *testing.T) {
	isolateConfigEnv(t)
	userBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", userBase)
	t.Setenv("APPDATA", userBase)

	userDir := filepath.Join(userBase, "aht")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, ext := range []string{".yaml", ".json"} {
		path := filepath.Join(userDir, "config"+ext)
		if err := os.WriteFile(path, []byte("[ui]\nsort = \"created\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := load(path); !errors.Is(err, strata.ErrUnsupportedFormat) {
			t.Fatalf("Load(%q) error = %v, want unsupported format", path, err)
		}

		if err := WriteFile(path); !errors.Is(err, strata.ErrUnsupportedFormat) {
			t.Fatalf("WriteFile(%q) error = %v, want unsupported format", path, err)
		}

		if _, err := EnsureFile(path); !errors.Is(err, strata.ErrUnsupportedFormat) {
			t.Fatalf("EnsureFile(%q) error = %v, want unsupported format", path, err)
		}
	}

	cfg, resolved, err := load("")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "updated" || resolved != filepath.Join(userDir, "config.toml") {
		t.Fatalf("config sort = %q, path = %q", cfg.UI.Sort, resolved)
	}

	t.Setenv(PathEnv, filepath.Join(userDir, "config.yaml"))

	if _, _, err := load(""); !errors.Is(err, strata.ErrUnsupportedFormat) {
		t.Fatalf("AHT_CONFIG YAML error = %v, want unsupported format", err)
	}

	t.Setenv(PathEnv, filepath.Join(userDir, "missing.yaml"))

	if _, _, err := load(""); !errors.Is(err, strata.ErrUnsupportedFormat) {
		t.Fatalf("missing AHT_CONFIG YAML error = %v, want unsupported format", err)
	}
}

func TestTOMLExtensionMatchesStrataSelection(t *testing.T) {
	isolateConfigEnv(t)
	path := filepath.Join(t.TempDir(), "config.TOML")

	created, err := EnsureFile(path)
	if err != nil || !created {
		t.Fatalf("EnsureFile(%q) = %t, %v", path, created, err)
	}

	if err := WriteFile(path); err != nil {
		t.Fatal(err)
	}

	cfg, resolved, err := load(path)
	if err != nil || resolved != path || cfg.UI.Sort != "updated" {
		t.Fatalf("Load(%q): sort = %q, resolved = %q, error = %v", path, cfg.UI.Sort, resolved, err)
	}
}

func TestParseDurationDayBounds(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"106752d", "-106752d", "213504d", "9223372036854775807d", "-9223372036854775808d"} {
		if _, err := ParseDuration(input); !errors.Is(err, ErrInvalidDuration) {
			t.Errorf("ParseDuration(%q) error = %v, want ErrInvalidDuration", input, err)
		}
	}

	const largestWholeDays = 106751 * 24 * time.Hour
	for _, tc := range []struct {
		input string
		want  time.Duration
	}{
		{input: "106751d", want: largestWholeDays},
		{input: "-106751d", want: -largestWholeDays},
	} {
		got, err := ParseDuration(tc.input)
		if err != nil {
			t.Fatal(err)
		}

		if got != tc.want {
			t.Errorf("ParseDuration(%q) = %s, want %s", tc.input, got, tc.want)
		}
	}
}

func TestLoadNormalizesUIValues(t *testing.T) {
	isolateConfigEnv(t)

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(
		path,
		[]byte("[ui]\nsort = ' Time '\ndefault_presence = ' ALL '\ntime_format = ' ISO8601 '\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := load(path)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "updated" || cfg.UI.DefaultPresence != "all" ||
		cfg.UI.TimeFormat != "iso8601" {
		t.Fatalf("noncanonical UI configuration: %+v", cfg.UI)
	}

	if err := os.WriteFile(path, []byte("[ui]\nsort = ' Agent '\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _, err = load(path)
	if err != nil || cfg.UI.Sort != "harness" {
		t.Fatalf("file alias: sort = %q, error = %v", cfg.UI.Sort, err)
	}
}

func TestLoadPreservesFilesystemError(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip(
			"Windows reports ERROR_PATH_NOT_FOUND instead of ENOTDIR for a file parent component",
		)
	}

	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	invalid := filepath.Join(path, "config.toml")

	_, statErr := os.Stat(invalid)
	if statErr == nil {
		t.Fatal("expected a non-directory path component error")
	}

	_, _, err := load(invalid)
	if !errors.Is(err, ErrAccessConfig) || errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("Load error = %v, want access error, not missing", err)
	}

	pathErr, ok := errors.AsType[*os.PathError](statErr)
	if !ok || !errors.Is(err, pathErr.Err) {
		t.Fatalf("Load error does not retain OS error: %v", err)
	}
}

func TestConcurrentEnsurePublishesOneCompleteConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")

	var (
		createdCount atomic.Int32
		group        sync.WaitGroup
	)

	const contenders = 16
	for range contenders {
		group.Go(func() {
			created, err := EnsureFile(path)
			if err != nil {
				t.Error(err)
				return
			}

			if created {
				createdCount.Add(1)
			}

			contents, err := os.ReadFile(path)
			if err != nil || string(contents) != DefaultTemplate() {
				t.Errorf("partially published config: %q, error: %v", contents, err)
			}
		})
	}

	group.Wait()

	if got := createdCount.Load(); got != 1 {
		t.Errorf("successful creators = %d, want 1", got)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("config permissions = %o", info.Mode().Perm())
	}
}

func TestWriteConfigReplacesWithoutMutatingExistingInode(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow replacing an open file handle via os.Rename")
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("old config"), 0o600); err != nil {
		t.Fatal(err)
	}

	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = old.Close() }()

	if err := WriteFile(path); err != nil {
		t.Fatal(err)
	}

	contents := make([]byte, len("old config"))
	if _, err := old.Read(contents); err != nil || string(contents) != "old config" {
		t.Fatalf("existing inode was overwritten: %q, %v", contents, err)
	}
}

func load(path string) (Config, string, error) {
	return loadConfig(Options{Path: path})
}

func TestConfigValuePreservesDefaultsTypesAndNormalizedKeys(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{false, true} {
		cfg := Config{}
		value := reflect.ValueOf(&cfg).Elem()

		var keys []string

		for i := range value.NumField() {
			group := value.Field(i)

			prefix := value.Type().Field(i).Tag.Get("toml")
			for j := range group.NumField() {
				field := group.Field(j)
				key := prefix + "." + group.Type().Field(j).Tag.Get("toml")
				keys = append(keys, key)
				cfg = Config{}

				switch field.Interface().(type) {
				case string:
					field.SetString(key)
				case []string:
					field.Set(reflect.ValueOf([]string{key}))
				case *bool:
					field.Set(reflect.ValueOf(new(enabled)))
				default:
					t.Fatalf("unhandled configuration type %s", field.Type())
				}

				want := field.Interface()
				if field.Kind() == reflect.Pointer {
					want = field.Elem().Interface()
				}

				got, ok := cfg.Get(" " + strings.ToUpper(key) + "\t")
				if !ok || !reflect.DeepEqual(want, got) {
					t.Fatalf("Get(%q) = %#v, %v; want %#v", key, got, ok, want)
				}
			}
		}

		gotKeys := Keys()
		slices.Sort(gotKeys)
		slices.Sort(keys)

		if diff := cmp.Diff(keys, gotKeys); diff != "" {
			t.Fatalf("config keys omit or duplicate fields (-want +got):\n%s", diff)
		}
	}

	cfg := Config{}
	if got, ok := cfg.Get("detection.screen_inspection"); !ok || got != true {
		t.Fatalf("unset screen inspection = %#v, %v; want true", got, ok)
	}

	if got, ok := cfg.Get("tracker.quiet"); !ok || got != false {
		t.Fatalf("unset quiet = %#v, %v; want false", got, ok)
	}

	if got, ok := cfg.Get("unknown"); ok || got != nil {
		t.Fatalf("unknown key = %#v, %v", got, ok)
	}
}

func loadConfig(opts Options) (Config, string, error) {
	cfg, _, resolved, err := Load(opts)
	return cfg, resolved, err
}

func TestSetFollowsSymlinkInReadOnlyDirectory(t *testing.T) {
	isolateConfigEnv(t)

	target := filepath.Join(t.TempDir(), "config.toml")
	if _, err := EnsureFile(target); err != nil {
		t.Fatal(err)
	}

	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "config.toml")

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(linkDir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(linkDir, 0o700); err != nil {
			t.Error(err)
		}
	})

	if err := Set(link, "ui.sort", "cwd"); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := load(target)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.UI.Sort != "cwd" {
		t.Fatalf("target sort = %q, want cwd", cfg.UI.Sort)
	}
}

func TestSetAcceptsScalarStringsMatchingFieldTypes(t *testing.T) {
	isolateConfigEnv(t)

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Set(path, "detection.manifests_dir", "123"); err != nil {
		t.Fatalf("Set numeric-looking string field: %v", err)
	}

	if err := Set(path, "ui.sort_desc", "1"); err != nil {
		t.Fatalf("Set numeric bool spelling: %v", err)
	}

	cfg, _, err := load(path)
	if err != nil {
		t.Fatalf("Load after Set: %v", err)
	}

	if cfg.Detection.ManifestsDir != "123" {
		t.Fatalf("Detection.ManifestsDir = %q, want 123", cfg.Detection.ManifestsDir)
	}

	if cfg.UI.SortDesc == nil || !*cfg.UI.SortDesc {
		t.Fatalf("UI.SortDesc = %v, want true", cfg.UI.SortDesc)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := Set(path, "ui.sort", "invalid-sort"); err == nil {
		t.Fatal("expected invalid ui.sort to fail")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(before, after) {
		t.Fatalf("failed Set modified config file:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
