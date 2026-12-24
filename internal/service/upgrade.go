package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

var errInstalledArguments = errors.New("cannot recover installed tracker settings")

// Upgrade refreshes an existing definition, preserving its stored options and
// running state. Missing services remain uninstalled.
func Upgrade(ctx context.Context, opts UpgradeOptions) (Result, error) {
	return defaultService.Upgrade(ctx, opts)
}

func (s *Service) Upgrade(ctx context.Context, opts UpgradeOptions) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("upgrade service: %w", err)
	}

	path, err := definitionPath()
	if err != nil {
		return Result{}, err
	}

	result := describeDefinition(path)

	previous, err := os.ReadFile(result.ManagedPath)
	if errors.Is(err, os.ErrNotExist) {
		result.Message = "not installed; skipped"
		return result, nil
	}

	if err != nil {
		return result, fmt.Errorf("read managed service: %w", err)
	}

	if !isManaged(string(previous)) {
		return result, fmt.Errorf("%w: %s", ErrForeign, result.ManagedPath)
	}

	result.Installed = true

	b, err := recoveredBackend(previous, opts.Binary, s.executor)
	if err != nil {
		return result, err
	}

	result.Current = string(previous) == b.content()

	state, err := b.status(ctx)
	if err != nil {
		return result, err
	}

	result.Running = state.Running
	restart := state.Running || (state.Loaded && !result.Current)

	if opts.DryRun {
		result.Message = "would update (stopped)"
		if restart {
			result.Message = "would update and restart"
		}

		return result, nil
	}

	return s.upgradeDefinition(ctx, b, result, previous, restart)
}

func (s *Service) upgradeDefinition(
	ctx context.Context,
	b backend,
	result Result,
	previous []byte,
	restart bool,
) (Result, error) {
	if !result.Current {
		if written, err := s.refreshUpgradeDefinition(ctx, b, result, restart); err != nil {
			if written {
				return result, s.rollbackUpgrade(ctx, b, result, previous, restart, err)
			}

			return result, err
		}
	}

	if restart {
		if err := b.restart(ctx); err != nil {
			return result, s.rollbackUpgrade(ctx, b, result, previous, restart, err)
		}
	}

	result.Changed = !result.Current || restart
	result.Current = true

	result.Message = "stopped (up to date)"
	if result.Changed {
		result.Message = "stopped (updated)"
	}

	if restart {
		result.Message = "updated and restarted"
	}

	return result, nil
}

func (s *Service) refreshUpgradeDefinition(
	ctx context.Context,
	b backend,
	result Result,
	restart bool,
) (bool, error) {
	written, err := writeAtomic(result.ManagedPath, []byte(b.content()))
	if err != nil {
		return written, err
	}

	if !restart {
		if err := b.reload(ctx); err != nil {
			return true, fmt.Errorf("reload upgraded tracker: %w", err)
		}
	}

	return true, nil
}

func (s *Service) rollbackUpgrade(
	ctx context.Context,
	b backend,
	result Result,
	previous []byte,
	restart bool,
	cause error,
) error {
	// Upgrade restores the previous manager state: stopped systemd units stay
	// stopped, while loaded launchd jobs must load the restored definition.
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRollbackTimeout)
	defer cancel()

	if _, err := writeAtomic(result.ManagedPath, previous); err != nil {
		return errors.Join(cause, fmt.Errorf("restore service definition: %w", err))
	}

	failures := []error{cause}
	if restart {
		failures = append(failures, b.restart(rollbackCtx))
	} else {
		failures = append(failures, b.reload(rollbackCtx))
	}

	return errors.Join(failures...)
}

func recoverOptions(args []string, binary string) (Options, error) {
	options := Options{
		Binary:      binary,
		StorePath:   "",
		Interval:    0,
		GracePeriod: 0,
		DryRun:      false,
		ConfigPath:  "",
		NoConfig:    false,
	}

	for i := 1; i < len(args); i++ {
		next, err := applyInstalledFlag(&options, args, i)
		if err != nil {
			return options, err
		}

		i = next
	}

	if options.StorePath == "" || options.Interval <= 0 {
		return options, errInstalledArguments
	}

	return options, nil
}

func applyInstalledFlag(opts *Options, args []string, index int) (int, error) {
	flag := args[index]

	switch flag {
	case "manage", "tracker", "run", "--quiet":
		return index, nil
	case "--no-config":
		opts.NoConfig = true

		return index, nil
	case "--store", "--interval", "--grace-period", "--config":
		if index+1 >= len(args) {
			return index, errInstalledArguments
		}

		return index + 1, applyInstalledValue(opts, flag, args[index+1])
	default:
		return index, fmt.Errorf("%w: unsupported argument %q", errInstalledArguments, flag)
	}
}

func applyInstalledValue(opts *Options, flag string, value string) error {
	switch flag {
	case "--store":
		opts.StorePath = value

		return nil
	case "--config":
		opts.ConfigPath = value

		return nil
	}

	duration, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errInstalledArguments, flag, err)
	}

	if flag == "--interval" {
		opts.Interval = duration
	} else {
		opts.GracePeriod = duration
	}

	return nil
}

func recoveredBackend(
	previous []byte,
	binary string,
	executor CommandExecutor,
) (backend, error) {
	args, err := installedArguments(previous)
	if err != nil {
		return nil, err
	}

	options, err := recoverOptions(args, binary)
	if err != nil {
		return nil, err
	}

	b, err := platformBackend(options, executor)
	if err != nil {
		return nil, err
	}

	return b, nil
}
