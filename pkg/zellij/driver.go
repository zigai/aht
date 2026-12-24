package zellij

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

var _ mux.Driver = (*Driver)(nil)

type Driver struct {
	ListOptions ListOptions
}

func NewDriver() Driver {
	return Driver{}
}

func (d Driver) Kind() registry.MultiplexerKind {
	return registry.MultiplexerZellij
}

// Current returns the enclosing Zellij context for the caller.
// If the caller is not inside Zellij, it returns an empty context and nil error.
func (d Driver) Current(ctx context.Context) (registry.Location, error) {
	if err := ctx.Err(); err != nil {
		var empty registry.Location
		return empty, fmt.Errorf("current zellij context: %w", err)
	}

	return locationFromEnv(os.Getenv), nil
}

func (d Driver) EnvKeys() []string { return []string{envSessionName, envPaneID} }

func (d Driver) LocationFromEnv(env func(string) string) registry.Location {
	return locationFromEnv(env)
}

// ListPanes enumerates live Zellij panes. With the default runner and socket
// directory, a process snapshot skips probing when no Zellij process is running.
func (d Driver) ListPanes(ctx context.Context, processes []mux.Process) ([]mux.Pane, error) {
	if processes != nil && d.ListOptions.Run == nil && d.ListOptions.SocketDir == "" &&
		!hasZellijProcess(processes) {
		return nil, nil
	}

	return ListPanesWithOptions(ctx, d.ListOptions)
}

func hasZellijProcess(processes []mux.Process) bool {
	for _, process := range processes {
		if strings.Contains(strings.ToLower(process.Name), "zellij") {
			return true
		}

		if len(process.Args) > 0 &&
			strings.Contains(strings.ToLower(filepath.Base(process.Args[0])), "zellij") {
			return true
		}
	}

	return false
}

func (d Driver) CapturePane(ctx context.Context, pane mux.Pane) (mux.ScreenSnapshot, error) {
	return CapturePaneWithOptions(
		ctx,
		pane,
		CaptureOptions{
			Run:            d.ListOptions.Run,
			SocketDir:      d.ListOptions.SocketDir,
			SessionInfoDir: d.ListOptions.SessionInfoDir,
			Now:            d.ListOptions.Now,
		},
	)
}

// Presence is always unknown: Zellij has no single-pane liveness query.
func (d Driver) Presence(context.Context, registry.Location) (registry.Presence, error) {
	return registry.PresenceUnknown, nil
}

// SamePane matches pane ids within one session; Zellij pane ids repeat across
// sessions.
func (d Driver) SamePane(a registry.Location, b registry.Location) bool {
	return a.Kind == registry.MultiplexerZellij && b.Kind == registry.MultiplexerZellij &&
		a.PaneID != "" && a.PaneID == b.PaneID &&
		a.SessionName != "" && a.SessionName == b.SessionName
}
