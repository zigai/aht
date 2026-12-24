//go:build linux

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var errManagerTestFailure = errors.New("manager test failure")

type recordingExecutor struct {
	calls  [][]string
	err    error
	failAt int
}

func (r *recordingExecutor) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := append([]string{name}, args...)

	r.calls = append(r.calls, call)
	if r.err != nil {
		return nil, r.err
	}

	if r.failAt > 0 && len(r.calls) == r.failAt {
		return nil, errManagerTestFailure
	}

	return nil, nil
}

type stateBackend struct {
	state    runtimeState
	rendered string
	calls    []string
}

func (b *stateBackend) describe() Result { return describeDefinition("/tmp/state-backend") }
func (b *stateBackend) content() string  { return b.rendered }
func (b *stateBackend) reload(context.Context) error {
	b.calls = append(b.calls, "reload")
	return nil
}

func (b *stateBackend) load(context.Context) error {
	b.calls = append(b.calls, "load")
	return nil
}

func (b *stateBackend) restart(context.Context) error {
	b.calls = append(b.calls, "restart")
	return nil
}

func (b *stateBackend) unload(context.Context) error {
	b.calls = append(b.calls, "unload")
	return nil
}

func (b *stateBackend) status(context.Context) (runtimeState, error) {
	return b.state, nil
}

func TestRenderSystemdUnit(t *testing.T) {
	got, err := RenderSystemdUnit(
		Options{
			Binary:      "/tmp/agent sessions",
			StorePath:   "/tmp/state.json",
			Interval:    3 * time.Second,
			GracePeriod: 0,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"# " + ManagedMarker,
		`ExecStart="/tmp/agent sessions" `,
		"--store /tmp/state.json",
		"--interval 3s",
		"--grace-period 0s",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rendered unit missing %q:\n%s", want, got)
		}
	}
}

func TestRenderSystemdUnitEscapesLiteralPercentSigns(t *testing.T) {
	got, err := RenderSystemdUnit(
		Options{Binary: "/tmp/%h/aht", StorePath: "/tmp/%u/state.json", Interval: 3 * time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(got, "ExecStart=/tmp/%%h/aht --store /tmp/%%u/state.json ") {
		t.Fatalf("systemd specifiers were not escaped: %s", got)
	}
}

func TestRenderSystemdUnitEscapesQuotesAndDollarSigns(t *testing.T) {
	for _, test := range []struct {
		name  string
		store string
		want  string
	}{
		{
			name:  "apostrophe",
			store: "/home/o'neil/state.json",
			want:  `ExecStart=/bin/aht --store "/home/o'neil/state.json" `,
		},
		{
			name:  "dollar",
			store: "/srv/a$b/${HOME}/state.json",
			want:  "ExecStart=/bin/aht --store /srv/a$$b/$${HOME}/state.json ",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := RenderSystemdUnit(
				Options{Binary: "/bin/aht", StorePath: test.store, Interval: 3 * time.Second},
			)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(got, test.want) {
				t.Fatalf("rendered unit missing %q:\n%s", test.want, got)
			}
		})
	}
}

func TestInstallUsesAtomicContentAndManagerArgv(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	executor := &recordingExecutor{}
	options := Options{
		Binary:    "/bin/aht",
		StorePath: filepath.Join(config, "store.json"),
		Interval:  3 * time.Second,
	}

	result, err := New(executor).Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Changed || !result.Current || !result.Installed {
		t.Fatalf("unexpected result: %+v", result)
	}

	content, err := os.ReadFile(filepath.Join(config, "systemd", "user", linuxUnitName))
	if err != nil {
		t.Fatal(err)
	}

	if !isManaged(string(content)) {
		t.Fatal("managed marker missing")
	}

	wantCalls := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", linuxUnitName},
	}
	if !reflect.DeepEqual(executor.calls, wantCalls) {
		t.Fatalf("calls = %#v, want %#v", executor.calls, wantCalls)
	}
}

func TestInstallDryRunAndForeignRefusal(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	path := filepath.Join(config, "systemd", "user", linuxUnitName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := New(
		&recordingExecutor{},
	).Install(context.Background(), Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second})
	if !errors.Is(err, ErrForeign) {
		t.Fatalf("error = %v, want ErrForeign", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	executor := &recordingExecutor{}

	options := Options{
		Binary:    "/bin/aht",
		StorePath: "/tmp/store",
		Interval:  time.Second,
		DryRun:    true,
	}

	result, err := New(executor).Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if result.Changed || result.Installed {
		t.Fatalf("dry-run mutated result: %+v", result)
	}

	if len(executor.calls) != 0 {
		t.Fatalf("dry-run manager calls = %#v", executor.calls)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run path error = %v", err)
	}
}

func TestStatusManagerStoppedIsRepresented(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	executor := &recordingExecutor{}

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}
	if _, err := New(executor).Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}

	executor.err = exec.CommandContext(t.Context(), "sh", "-c", "exit 3").Run()
	if executor.err == nil {
		t.Fatal("expected inactive exit status")
	}

	result, err := New(executor).Status(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if result.Running {
		t.Fatalf("stopped service marked running: %+v", result)
	}

	if result.Message != "not running" {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestStatusPropagatesManagerCancellation(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	manager := New(&recordingExecutor{})
	if _, err := manager.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}

	_, err := New(&recordingExecutor{err: context.Canceled}).Status(context.Background(), options)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Status() error = %v, want context.Canceled", err)
	}
}

func TestStatusReportsRunningStaleService(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	path := filepath.Join(config, "systemd", "user", linuxUnitName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		path,
		[]byte("# "+ManagedMarker+"\n# version: 2\nstale"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	result, err := New(&recordingExecutor{}).Status(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if result.Current || !result.Running || result.Message != "stale; running" {
		t.Fatalf("stale service status = %+v", result)
	}
}

func TestUpdateRestartsManagedService(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	if err := os.MkdirAll(filepath.Join(config, "systemd", "user"), 0o755); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(config, "systemd", "user", linuxUnitName)
	if err := os.WriteFile(
		path,
		[]byte("# "+ManagedMarker+"\n# version: 5\nstale"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	executor := &recordingExecutor{}

	result, err := New(executor).Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Changed || result.Message != "updated" {
		t.Fatalf("unexpected result: %+v", result)
	}

	wantCalls := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", linuxUnitName},
		{"systemctl", "--user", "restart", linuxUnitName},
	}
	if !reflect.DeepEqual(executor.calls, wantCalls) {
		t.Fatalf("calls = %#v, want %#v", executor.calls, wantCalls)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(content), "# "+ManagedMarker) ||
		!strings.Contains(string(content), "# version: "+strconv.Itoa(ManagedVersion)) ||
		!strings.Contains(string(content), " manage tracker run ") {
		t.Fatalf("updated service did not migrate command surface: %s", content)
	}
}

func TestUpdateCurrentRunningServiceRestartsExecutable(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}
	executor := &recordingExecutor{}

	manager := New(executor)
	if _, err := manager.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}

	executor.calls = nil

	result, err := manager.Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Changed || !result.Installed || !result.Current || !result.Running ||
		result.Message != "restarted" {
		t.Fatalf("unexpected update result: %+v", result)
	}

	if len(executor.calls) != 4 || executor.calls[1][2] != "daemon-reload" ||
		executor.calls[2][2] != "enable" || executor.calls[3][2] != "restart" {
		t.Fatalf(
			"manager calls = %#v, want status, daemon-reload, enable and restart",
			executor.calls,
		)
	}
}

func TestUpdateCurrentRunningServiceDryRunAndFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}
	executor := &recordingExecutor{}

	manager := New(executor)
	if _, err := manager.Install(t.Context(), options); err != nil {
		t.Fatal(err)
	}

	executor.calls = nil
	options.DryRun = true

	result, err := manager.Install(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}

	if result.Changed || result.Message != "would restart" || len(executor.calls) != 1 {
		t.Fatalf("dry run = %+v, calls = %#v", result, executor.calls)
	}

	options.DryRun = false
	executor.calls = nil
	executor.failAt = 2

	result, err = manager.Install(t.Context(), options)
	if !errors.Is(err, errManagerTestFailure) || result.Changed {
		t.Fatalf("failed restart = %+v, error = %v", result, err)
	}
}

func TestUpdateManagerFailureRestoresRetryableDefinition(t *testing.T) {
	for _, test := range []struct {
		name   string
		failAt int
	}{{name: "reload", failAt: 1}, {name: "enable", failAt: 2}, {name: "restart", failAt: 3}} {
		t.Run(test.name, func(t *testing.T) {
			requireRetryableUpdateAfterManagerFailure(t, test.failAt)
		})
	}
}

func requireRetryableUpdateAfterManagerFailure(t *testing.T, failAt int) {
	t.Helper()
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	path := filepath.Join(config, "systemd", "user", linuxUnitName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	previous := []byte("# " + ManagedMarker + "\n# version: 2\nstale\n")
	if err := os.WriteFile(path, previous, 0o644); err != nil {
		t.Fatal(err)
	}

	executor := &recordingExecutor{failAt: failAt}
	manager := New(executor)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}
	if _, err := manager.Install(
		context.Background(),
		options,
	); !errors.Is(
		err,
		errManagerTestFailure,
	) {
		t.Fatalf("Update() error = %v, want manager failure", err)
	}

	restored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if string(restored) != string(previous) {
		t.Fatalf("service definition after rollback = %q, want %q", restored, previous)
	}

	executor.calls = nil
	executor.failAt = 0

	result, err := manager.Install(context.Background(), options)
	if err != nil {
		t.Fatalf("retry Update() error = %v", err)
	}

	if !result.Changed || !result.Current {
		t.Fatalf("retry result = %#v", result)
	}
}

func TestInstallManagerFailureRemovesPublishedDefinition(t *testing.T) {
	for _, test := range []struct {
		name   string
		failAt int
	}{{name: "reload", failAt: 1}, {name: "load", failAt: 2}} {
		t.Run(test.name, func(t *testing.T) {
			requireRetryableInstallAfterManagerFailure(t, test.failAt)
		})
	}
}

func requireRetryableInstallAfterManagerFailure(t *testing.T, failAt int) {
	t.Helper()
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	executor := &recordingExecutor{failAt: failAt}
	manager := New(executor)
	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	result, err := manager.Install(context.Background(), options)
	if !errors.Is(err, errManagerTestFailure) {
		t.Fatalf("Install() error = %v, want manager failure", err)
	}

	if _, statErr := os.Stat(result.ManagedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed install definition remains: %v", statErr)
	}

	executor.calls = nil
	executor.failAt = 0

	if _, err := manager.Install(context.Background(), options); err != nil {
		t.Fatalf("retry Install() error = %v", err)
	}
}

func TestUninstallRemovesManagedServiceAndIsIdempotent(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}
	executor := &recordingExecutor{}
	manager := New(executor)

	installed, err := manager.Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	executor.calls = nil

	result, err := manager.Uninstall(context.Background(), UninstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if !result.Changed || result.Installed || result.Message != "uninstalled" {
		t.Fatalf("unexpected uninstall result: %+v", result)
	}

	if _, err := os.Stat(installed.ManagedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed service remains: %v", err)
	}

	if len(executor.calls) == 0 {
		t.Fatal("uninstall did not invoke the service manager")
	}

	executor.calls = nil

	result, err = manager.Uninstall(context.Background(), UninstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if result.Changed || result.Message != "not installed" || len(executor.calls) != 0 {
		t.Fatalf("second uninstall was not idempotent: %+v calls=%v", result, executor.calls)
	}
}

func TestUninstallReloadFailureRestoresRetryableDefinition(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)

	executor := &recordingExecutor{}
	manager := New(executor)
	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	installed, err := manager.Install(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}

	executor.calls = nil
	executor.failAt = 2

	if _, err := manager.Uninstall(
		context.Background(),
		UninstallOptions{},
	); !errors.Is(
		err,
		errManagerTestFailure,
	) {
		t.Fatalf("Uninstall() error = %v, want manager failure", err)
	}

	if _, err := os.Stat(installed.ManagedPath); err != nil {
		t.Fatalf("service definition was not restored: %v", err)
	}

	executor.calls = nil
	executor.failAt = 0

	result, err := manager.Uninstall(context.Background(), UninstallOptions{})
	if err != nil {
		t.Fatalf("retry Uninstall() error = %v", err)
	}

	if !result.Changed || result.Installed {
		t.Fatalf("retry uninstall result = %#v", result)
	}
}

func TestNormalizeOptionsResolvesBinaryFromPath(t *testing.T) {
	binDir := t.TempDir()
	binary := filepath.Join(binDir, "aht")

	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)

	options, err := resolveOptions(
		Options{Binary: "aht", StorePath: "state.json", Interval: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}

	if options.Binary != binary {
		t.Fatalf("resolved executable = %q, want %q", options.Binary, binary)
	}

	_, err = resolveOptions(
		Options{Binary: "missing-aht", StorePath: "state.json", Interval: time.Second},
	)
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing executable error = %v", err)
	}
}

func TestStatusPropagatesManagerFailures(t *testing.T) {
	t.Parallel()

	for _, cause := range []error{exec.ErrNotFound, os.ErrPermission, errManagerTestFailure, context.Canceled} {
		backend := linuxBackend{executor: &recordingExecutor{err: cause}}

		state, err := backend.status(t.Context())
		if state.Running || !errors.Is(err, cause) {
			t.Errorf("status for %v = (%v, %v), want original failure", cause, state.Running, err)
		}
	}
}

func TestExecutorPreservesCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := (osCommandExecutor{}).Run(ctx, "sh", "-c", "exit 0")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("executor cancellation error = %v", err)
	}
}

func TestUpdateReloadsCurrentUnitBeforeRestart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	options := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: 7 * time.Second}

	unit, err := RenderSystemdUnit(options)
	if err != nil {
		t.Fatal(err)
	}

	path, err := definitionPath()
	if err != nil {
		t.Fatal(err)
	}

	// The unit file was published by an update that stopped before daemon-reload.
	if _, err := writeAtomic(path, []byte(unit)); err != nil {
		t.Fatal(err)
	}

	executor := &recordingExecutor{}

	if _, err := New(executor).Install(t.Context(), options); err != nil {
		t.Fatal(err)
	}

	requireReloadBeforeRestart(t, executor.calls)
}

func requireReloadBeforeRestart(t *testing.T, calls [][]string) {
	t.Helper()

	reload := slices.IndexFunc(calls, func(call []string) bool {
		return slices.Equal(call, []string{"systemctl", "--user", "daemon-reload"})
	})
	restart := slices.IndexFunc(calls, func(call []string) bool {
		return slices.Equal(call, []string{"systemctl", "--user", "restart", linuxUnitName})
	})

	if restart < 0 || reload < 0 || reload > restart {
		t.Fatalf("manager calls = %v, want daemon-reload before restart", calls)
	}
}

func TestRenderSystemdUnitCarriesConfigProvenance(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")

	tests := []struct {
		name    string
		options Options
		want    string
	}{
		{
			name: "config path",
			options: Options{
				Binary:     "/bin/aht",
				StorePath:  "/tmp/store",
				Interval:   time.Second,
				ConfigPath: config,
			},
			want: "/bin/aht --config " + config + " --store /tmp/store",
		},
		{
			name: "no config",
			options: Options{
				Binary:    "/bin/aht",
				StorePath: "/tmp/store",
				Interval:  time.Second,
				NoConfig:  true,
			},
			want: "/bin/aht --no-config --store /tmp/store",
		},
		{
			name: "default config discovery",
			options: Options{
				Binary:    "/bin/aht",
				StorePath: "/tmp/store",
				Interval:  time.Second,
			},
			want: "/bin/aht --store /tmp/store",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			unit, err := RenderSystemdUnit(test.options)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(unit, "ExecStart="+test.want+" ") {
				t.Fatalf("rendered unit missing %q:\n%s", test.want, unit)
			}
		})
	}
}

func TestRecoverOptionsPreservesConfigProvenance(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name    string
		options Options
	}{
		{
			name: "config path",
			options: Options{
				Binary:      "/bin/aht",
				StorePath:   filepath.Join(dir, "state.json"),
				Interval:    3 * time.Second,
				GracePeriod: 5 * time.Second,
				ConfigPath:  filepath.Join(dir, "aht config.toml"),
			},
		},
		{
			name: "no config",
			options: Options{
				Binary:    "/bin/aht",
				StorePath: filepath.Join(dir, "state.json"),
				Interval:  3 * time.Second,
				NoConfig:  true,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			unit, err := RenderSystemdUnit(test.options)
			if err != nil {
				t.Fatal(err)
			}

			args, err := installedArguments([]byte(unit))
			if err != nil {
				t.Fatal(err)
			}

			recovered, err := recoverOptions(args, test.options.Binary)
			if err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(recovered, test.options) {
				t.Fatalf("recovered = %+v, want %+v", recovered, test.options)
			}
		})
	}
}

func TestNormalizeOptionsResolvesAndRejectsConfig(t *testing.T) {
	base := Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second}

	relative := base
	relative.ConfigPath = "relative.toml"

	resolved, err := resolveOptions(relative)
	if err != nil {
		t.Fatal(err)
	}

	if !filepath.IsAbs(resolved.ConfigPath) ||
		resolved.ConfigPath != filepath.Clean(resolved.ConfigPath) {
		t.Fatalf("config path = %q, want an absolute cleaned path", resolved.ConfigPath)
	}

	stdin := base

	stdin.ConfigPath = "-"
	if _, err := resolveOptions(stdin); !errors.Is(err, errConfigStdin) {
		t.Fatalf("stdin config error = %v", err)
	}

	conflict := base

	conflict.ConfigPath = "/tmp/config.toml"

	conflict.NoConfig = true
	if _, err := resolveOptions(conflict); !errors.Is(err, errConfigConflict) {
		t.Fatalf("conflicting config error = %v", err)
	}
}

func TestApplyCurrentRestartReportsRunning(t *testing.T) {
	backend := &stateBackend{state: runtimeState{Loaded: true, Running: false}}

	result, err := New(&recordingExecutor{}).applyCurrent(
		t.Context(),
		Options{Binary: "/bin/aht", StorePath: "/tmp/store", Interval: time.Second},
		backend,
		backend.describe(),
	)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Running || !result.Changed || result.Message != "restarted" {
		t.Fatalf("result = %+v, want restarted and running", result)
	}

	if !reflect.DeepEqual(backend.calls, []string{"restart"}) {
		t.Fatalf("backend calls = %v, want restart", backend.calls)
	}
}

func TestPublishFreshInstallWriteFailureSkipsRollback(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := &stateBackend{rendered: "unit-content"}
	path := filepath.Join(blocker, "aht-observer.service")

	err := New(&recordingExecutor{}).publishDefinition(t.Context(), backend, path, nil, false)
	if err == nil {
		t.Fatal("expected write error")
	}

	if len(backend.calls) != 0 {
		t.Fatalf("backend calls = %v, want none when file was never written", backend.calls)
	}
}
