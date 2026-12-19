package tern

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	_ mux.Driver      = (*Driver)(nil)
	_ mux.Interrupter = (*Driver)(nil)
	_ mux.KeySender   = (*Driver)(nil)
)

// Driver integrates Stencil Tern with AHT's multiplexer abstraction.
type Driver struct {
	ListOptions ListOptions
}

// NewDriver constructs a Driver using the default Tern CLI executable.
func NewDriver() Driver {
	return Driver{}
}

func (d Driver) Kind() registry.MultiplexerKind {
	return registry.MultiplexerTern
}

func (d Driver) Current(ctx context.Context) (registry.Location, error) {
	if err := ctx.Err(); err != nil {
		var empty registry.Location
		return empty, fmt.Errorf("current tern context: %w", err)
	}

	return locationFromEnv(os.Getenv), nil
}

func (d Driver) EnvKeys() []string {
	return []string{envTermProgram, envPane, envPaneSocket, envWindowKey, envDaemonSocket}
}

func (d Driver) LocationFromEnv(env func(string) string) registry.Location {
	return locationFromEnv(env)
}

func (d Driver) ListPanes(ctx context.Context, processes []mux.Process) ([]mux.Pane, error) {
	if processes != nil && d.ListOptions.Run == nil && !hasTernProcess(processes) {
		return nil, nil
	}

	return ListPanesWithOptions(ctx, d.ListOptions)
}

func hasTernProcess(processes []mux.Process) bool {
	for _, process := range processes {
		if strings.Contains(strings.ToLower(process.Name), "tern") {
			return true
		}

		if len(process.Args) > 0 &&
			strings.Contains(strings.ToLower(filepath.Base(process.Args[0])), "tern") {
			return true
		}
	}

	return false
}

func (d Driver) CapturePane(ctx context.Context, pane mux.Pane) (mux.ScreenSnapshot, error) {
	return CapturePaneWithOptions(ctx, pane, CaptureOptions{
		Run:      d.ListOptions.Run,
		LookPath: d.ListOptions.LookPath,
	})
}

func (d Driver) Presence(ctx context.Context, location registry.Location) (registry.Presence, error) {
	if location.Kind != registry.MultiplexerTern || location.PaneID == "" {
		return registry.PresenceUnknown, nil
	}

	panes, err := ListPanesWithOptions(ctx, d.ListOptions)
	if err != nil {
		return registry.PresenceUnknown, err
	}

	for _, pane := range panes {
		if d.SamePane(pane.Location, location) {
			return registry.PresenceLive, nil
		}
	}

	return registry.PresenceGone, nil
}

func (d Driver) SamePane(a registry.Location, b registry.Location) bool {
	if a.Kind != registry.MultiplexerTern || b.Kind != registry.MultiplexerTern ||
		a.PaneID == "" || a.PaneID != b.PaneID {
		return false
	}

	if a.ServerID != "" && b.ServerID != "" {
		return registry.PathsEqual(a.ServerID, b.ServerID)
	}

	return true
}

func (d Driver) SendInterrupt(ctx context.Context, serverIdentity string, paneID string) error {
	return d.SendKeys(ctx, serverIdentity, paneID, "ctrl+c")
}

func (d Driver) SendKeys(ctx context.Context, serverIdentity string, paneID string, keys ...string) error {
	if paneID == "" {
		return errPaneRequired
	}

	if len(keys) == 0 {
		return nil
	}

	expectedServer := d.ListOptions.ServerID
	if expectedServer == "" {
		expectedServer = DefaultServerID(os.Getenv)
	}
	if serverIdentity != "" && !registry.PathsEqual(serverIdentity, expectedServer) {
		return fmt.Errorf(
			"tern send keys %s: daemon %s does not match active daemon %s",
			paneID,
			serverIdentity,
			expectedServer,
		)
	}

	run := d.ListOptions.Run
	if run == nil {
		bin, ok := FindExecutable(d.ListOptions.LookPath)
		if !ok {
			return errors.New("tern executable not found")
		}

		run = commandRunner(bin)
	}

	args := make([]string, 0, len(keys)+3)
	args = append(args, "send", paneID, "keys")
	for _, key := range keys {
		args = append(args, NormalizeKey(key))
	}

	_, err := run(ctx, nil, args...)
	if err != nil {
		return fmt.Errorf("tern send keys %s: %w", paneID, err)
	}

	return nil
}
