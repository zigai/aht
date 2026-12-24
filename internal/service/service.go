package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/command"
)

const (
	ManagedVersion                 = 8
	ManagedMarker                  = "aht managed observer service"
	serviceDirectoryMode           = 0o755
	serviceRollbackTimeout         = 10 * time.Second
	serviceCommandTimeout          = 30 * time.Second
	serviceCommandOutputLimitBytes = 4 << 20
)

var (
	ErrForeign             = errors.New("service path contains foreign content")
	errBinaryRequired      = errors.New("binary is required")
	errStorePathRequired   = errors.New("store path is required")
	errNonPositiveInterval = errors.New("interval must be positive")
	errNegativeGracePeriod = errors.New("grace period must be nonnegative")
	errConfigStdin         = errors.New(`config path "-" cannot be used for a background service`)
	errConfigConflict      = errors.New("config path and no-config cannot be combined")
	defaultService         = New(nil)
)

type Options struct {
	Binary      string
	StorePath   string
	Interval    time.Duration
	GracePeriod time.Duration
	DryRun      bool
	//exhaustruct:optional
	ConfigPath string
	//exhaustruct:optional
	NoConfig bool
}

//exhaustruct:optional
type UninstallOptions struct {
	DryRun bool
}

//exhaustruct:optional
type UpgradeOptions struct {
	Binary string
	DryRun bool
}

type Result struct {
	Platform       string `json:"platform"`
	Manager        string `json:"manager"`
	ManagedPath    string `json:"managed_path"`
	ManagedVersion int    `json:"managed_version"`
	Installed      bool   `json:"installed"`
	Current        bool   `json:"current"`
	Running        bool   `json:"running"`
	Changed        bool   `json:"changed"`
	Message        string `json:"message"`
}

// LogLocation says where the service manager keeps the observer's output.
// Source is "journald" when output is readable and "none" when it is discarded.
type LogLocation struct {
	Platform string `json:"platform"`
	Manager  string `json:"manager"`
	Unit     string `json:"unit"`
	Source   string `json:"source"`
}

// CommandExecutor runs a manager command without invoking a shell.
type CommandExecutor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type Service struct {
	executor CommandExecutor
}

type osCommandExecutor struct{}

func (osCommandExecutor) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, err := command.RunWithLimits(
		ctx,
		serviceCommandTimeout,
		serviceCommandOutputLimitBytes,
		name,
		nil,
		args...,
	)
	if err != nil {
		return output, fmt.Errorf("execute service manager: %w", err)
	}

	return output, nil
}

func New(executor CommandExecutor) *Service {
	if executor == nil {
		return &Service{executor: osCommandExecutor{}}
	}

	return &Service{executor: executor}
}

func Install(ctx context.Context, opts Options) (Result, error) {
	return defaultService.Install(ctx, opts)
}

func Uninstall(ctx context.Context, opts UninstallOptions) (Result, error) {
	return defaultService.Uninstall(ctx, opts)
}

func Status(ctx context.Context, opts Options) (Result, error) {
	return defaultService.Status(ctx, opts)
}

func (s *Service) Uninstall(ctx context.Context, opts UninstallOptions) (Result, error) {
	backend, err := definitionBackend("", s.executor)
	if err != nil {
		return Result{}, err
	}

	result := backend.describe()

	content, readErr := os.ReadFile(result.ManagedPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			result.Message = "not installed"
			return result, nil
		}

		return result, fmt.Errorf("read managed service: %w", readErr)
	}

	if !isManaged(string(content)) {
		return result, fmt.Errorf("%w: %s", ErrForeign, result.ManagedPath)
	}

	result.Installed = true
	if opts.DryRun {
		result.Message = "would uninstall"
		return result, nil
	}

	if err := backend.unload(ctx); err != nil {
		return result, err
	}

	if err := os.Remove(result.ManagedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		cause := fmt.Errorf("remove managed service: %w", err)

		return result, s.rollbackDefinition(ctx, backend, result.ManagedPath, content, true, cause)
	}

	if err := backend.reload(ctx); err != nil {
		return result, s.rollbackDefinition(ctx, backend, result.ManagedPath, content, true, err)
	}

	result.Installed, result.Current, result.Changed, result.Message = false, false, true, "uninstalled"

	return result, nil
}

func (s *Service) Status(ctx context.Context, opts Options) (Result, error) {
	backend, err := platformBackend(opts, s.executor)
	if err != nil {
		return Result{}, err
	}

	result := backend.describe()

	content, readErr := os.ReadFile(result.ManagedPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			result.Message = "not installed"
			return result, nil
		}

		return result, fmt.Errorf("read managed service: %w", readErr)
	}

	result.Installed = true

	result.Current = string(content) == backend.content()
	if !isManaged(string(content)) {
		return result, fmt.Errorf("%w: %s", ErrForeign, result.ManagedPath)
	}

	state, err := backend.status(ctx)
	if err != nil {
		return result, err
	}

	result.Running, result.Message = state.Running, state.Message
	if !result.Current {
		result.Message = "stale; " + result.Message
	} else if result.Running && result.Message == "" {
		result.Message = "running"
	}

	return result, nil
}

// TrackerArgs returns the aht arguments that run the tracker on storePath. A
// zero interval leaves the interval and grace period to the tracker's
// configuration.
func TrackerArgs(storePath string, interval time.Duration, grace time.Duration) []string {
	args := []string{"--store", storePath, "manage", "tracker", "run"}
	if interval > 0 {
		args = append(args, "--interval", interval.String(), "--grace-period", grace.String())
	}

	return append(args, "--quiet")
}

func (s *Service) Install(ctx context.Context, opts Options) (Result, error) {
	backend, err := platformBackend(opts, s.executor)
	if err != nil {
		return Result{}, err
	}

	result := backend.describe()

	content, installed, err := managedServiceDefinition(result.ManagedPath)
	if err != nil {
		return result, err
	}

	result.Installed = installed

	result.Current = installed && string(content) == backend.content()
	if installed && result.Current {
		return s.applyCurrent(ctx, opts, backend, result)
	}

	if opts.DryRun {
		if installed {
			result.Message = "would update"
		} else {
			result.Message = "would install"
		}

		return result, nil
	}

	if err := s.publishDefinition(
		ctx,
		backend,
		result.ManagedPath,
		content,
		installed,
	); err != nil {
		return result, err
	}

	result.Installed, result.Current, result.Running, result.Changed = true, true, true, true
	if installed {
		result.Message = "updated"
	} else {
		result.Message = "installed"
	}

	return result, nil
}

func (s *Service) publishDefinition(
	ctx context.Context,
	backend backend,
	path string,
	previous []byte,
	installed bool,
) error {
	if written, err := writeAtomic(path, []byte(backend.content())); err != nil {
		if written {
			return s.rollbackDefinition(ctx, backend, path, previous, installed, err)
		}

		return err
	}

	if installed {
		if err := backend.restart(ctx); err != nil {
			return s.rollbackDefinition(ctx, backend, path, previous, true, err)
		}
	} else {
		if err := backend.reload(ctx); err != nil {
			return s.rollbackDefinition(ctx, backend, path, previous, false, err)
		}

		if err := backend.load(ctx); err != nil {
			return s.rollbackDefinition(ctx, backend, path, previous, false, err)
		}
	}

	return nil
}

func (s *Service) applyCurrent(
	ctx context.Context,
	opts Options,
	backend backend,
	result Result,
) (Result, error) {
	state, err := backend.status(ctx)
	if err != nil {
		return result, err
	}

	result.Running = state.Running

	if !state.Loaded {
		if opts.DryRun {
			result.Message = "would start"
			return result, nil
		}

		if err := backend.load(ctx); err != nil {
			return result, err
		}

		result.Running, result.Changed, result.Message = true, true, "started"

		return result, nil
	}

	// An unchanged service definition does not imply an unchanged executable,
	// so the tracker restarts to pick up an installed replacement.
	if opts.DryRun {
		result.Message = "would restart"
		return result, nil
	}

	if err := backend.restart(ctx); err != nil {
		return result, err
	}

	result.Running, result.Changed, result.Message = true, true, "restarted"

	return result, nil
}

func (s *Service) rollbackDefinition(
	ctx context.Context,
	backend backend,
	path string,
	previous []byte,
	previouslyInstalled bool,
	cause error,
) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRollbackTimeout)
	defer cancel()

	failures := []error{cause}

	if previouslyInstalled {
		if _, err := writeAtomic(path, previous); err != nil {
			return errors.Join(cause, fmt.Errorf("restoring service definition: %w", err))
		}

		if err := backend.restart(rollbackCtx); err != nil {
			failures = append(failures, fmt.Errorf("restarting restored service: %w", err))
		}

		return errors.Join(failures...)
	}

	if err := backend.unload(rollbackCtx); err != nil {
		failures = append(failures, fmt.Errorf("unloading failed service installation: %w", err))
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		failures = append(failures, fmt.Errorf("removing failed service definition: %w", err))
	}

	if err := backend.reload(rollbackCtx); err != nil {
		failures = append(failures, fmt.Errorf("reloading manager after service rollback: %w", err))
	}

	return errors.Join(failures...)
}

func managedServiceDefinition(path string) ([]byte, bool, error) {
	content, err := os.ReadFile(path)
	installed := err == nil

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("read managed service: %w", err)
	}

	if installed && !isManaged(string(content)) {
		return nil, false, fmt.Errorf("%w: %s", ErrForeign, path)
	}

	return content, installed, nil
}

func writeAtomic(path string, content []byte) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), serviceDirectoryMode); err != nil {
		return false, fmt.Errorf("create service directory: %w", err)
	}

	temp, err := os.CreateTemp(filepath.Dir(path), ".aht-service-*")
	if err != nil {
		return false, fmt.Errorf("create temporary service: %w", err)
	}

	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()

	if err := temp.Chmod(0o644); err != nil {
		_ = temp.Close()
		return false, fmt.Errorf("set service mode: %w", err)
	}

	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		return false, fmt.Errorf("write service: %w", err)
	}

	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return false, fmt.Errorf("sync service: %w", err)
	}

	if err := temp.Close(); err != nil {
		return false, fmt.Errorf("close service: %w", err)
	}

	if err := os.Rename(tempName, path); err != nil {
		return false, fmt.Errorf("replace service: %w", err)
	}

	return true, syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	// Windows does not support FlushFileBuffers on directory handles.
	if runtime.GOOS == "windows" {
		return nil
	}

	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open service directory: %w", err)
	}
	defer func() { _ = directory.Close() }()

	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync service directory: %w", err)
	}

	return nil
}

func isManaged(content string) bool {
	if !strings.Contains(content, ManagedMarker) {
		return false
	}

	for line := range strings.Lines(content) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "# version: ")
		if !ok {
			value, ok = strings.CutPrefix(strings.TrimSpace(line), "<!-- version: ")
			if !ok || !strings.HasSuffix(value, " -->") {
				continue
			}

			value = strings.TrimSuffix(value, " -->")
		}

		version, err := strconv.Atoi(value)
		if err == nil && version >= 2 && version <= ManagedVersion {
			return true
		}
	}

	return false
}

func serviceMissingOutput(output []byte) bool {
	message := strings.ToLower(string(output))

	return strings.Contains(message, "not loaded") ||
		strings.Contains(message, "not found") ||
		strings.Contains(message, "does not exist") ||
		strings.Contains(message, "could not find")
}

func wrapManagerError(action string, output []byte, err error) error {
	message := strings.TrimSpace(string(output))
	if message == "" {
		return fmt.Errorf("%s: %w", action, err)
	}

	return fmt.Errorf("%s: %w (%s)", action, err, message)
}

func trackerCommand(opts Options) []string {
	return append([]string{opts.Binary}, configuredTrackerArgs(opts)...)
}

func configuredTrackerArgs(opts Options) []string {
	tracker := TrackerArgs(opts.StorePath, opts.Interval, opts.GracePeriod)

	switch {
	case opts.NoConfig:
		return append([]string{"--no-config"}, tracker...)
	case opts.ConfigPath != "":
		return append([]string{"--config", opts.ConfigPath}, tracker...)
	default:
		return tracker
	}
}

func describeDefinition(path string) Result {
	return Result{
		Platform:       platformName,
		Manager:        managerName,
		ManagedPath:    path,
		ManagedVersion: ManagedVersion,
		Installed:      false,
		Current:        false,
		Running:        false,
		Changed:        false,
		Message:        "",
	}
}

func resolveOptions(opts Options) (Options, error) {
	if opts.Binary == "" {
		return opts, errBinaryRequired
	}

	if opts.StorePath == "" {
		return opts, errStorePathRequired
	}

	binary := opts.Binary
	if filepath.Base(binary) == binary {
		resolved, err := exec.LookPath(binary)
		if err != nil {
			return opts, fmt.Errorf("find binary %q: %w", binary, err)
		}

		binary = resolved
	}

	binary, err := filepath.Abs(binary)
	if err != nil {
		return opts, fmt.Errorf("resolve binary: %w", err)
	}

	store, err := filepath.Abs(opts.StorePath)
	if err != nil {
		return opts, fmt.Errorf("resolve store: %w", err)
	}

	if opts.Interval <= 0 {
		return opts, errNonPositiveInterval
	}

	if opts.GracePeriod < 0 {
		return opts, errNegativeGracePeriod
	}

	opts.Binary, opts.StorePath = binary, store

	return resolveConfig(opts)
}

func resolveConfig(opts Options) (Options, error) {
	if opts.NoConfig {
		if opts.ConfigPath != "" {
			return opts, errConfigConflict
		}

		return opts, nil
	}

	if opts.ConfigPath == "" {
		return opts, nil
	}

	if opts.ConfigPath == "-" {
		return opts, errConfigStdin
	}

	config, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return opts, fmt.Errorf("resolve config: %w", err)
	}

	opts.ConfigPath = config

	return opts, nil
}
