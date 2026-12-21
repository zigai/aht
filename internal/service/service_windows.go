//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	platformName = "windows"
	managerName  = "manual"
)

var _ backend = (*windowsBackend)(nil)

type windowsBackend struct {
	path string
}

func platformBackend(_ Options) (backend, error) {
	return definitionBackend("")
}

func definitionBackend(_ string) (backend, error) {
	path, err := definitionPath()
	if err != nil {
		return nil, err
	}

	return &windowsBackend{path: path}, nil
}

func definitionPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}

	return filepath.Join(base, "aht", "observer-service.json"), nil
}

func installedArguments(_ []byte) ([]string, error) {
	return nil, fmt.Errorf(
		"background service upgrade is not supported on Windows: %w",
		errors.ErrUnsupported,
	)
}

func ObserverLogLocation() LogLocation {
	return LogLocation{
		Platform: platformName,
		Manager:  managerName,
		Unit:     "aht-observer",
		Source:   "none",
	}
}

func (b *windowsBackend) describe() Result {
	return describeDefinition(b.path)
}

func (*windowsBackend) content() string { return "" }

func (*windowsBackend) reload(context.Context, CommandExecutor) error {
	return fmt.Errorf(
		"background service management is not supported on Windows: %w",
		errors.ErrUnsupported,
	)
}

func (*windowsBackend) load(context.Context, CommandExecutor) error {
	return fmt.Errorf(
		"background service management is not supported on Windows: %w",
		errors.ErrUnsupported,
	)
}

func (*windowsBackend) restart(context.Context, CommandExecutor) error {
	return fmt.Errorf(
		"background service management is not supported on Windows: %w",
		errors.ErrUnsupported,
	)
}

func (*windowsBackend) unload(context.Context, CommandExecutor) error {
	return fmt.Errorf(
		"background service management is not supported on Windows: %w",
		errors.ErrUnsupported,
	)
}

func (*windowsBackend) running(context.Context, CommandExecutor) (runtimeState, error) {
	return runtimeState{
		Running: false,
		Loaded:  false,
		Message: "background service manager is not supported on Windows",
	}, nil
}
