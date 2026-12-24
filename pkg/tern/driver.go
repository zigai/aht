package tern

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	_ mux.Driver        = (*Driver)(nil)
	_ mux.Interrupter   = (*Driver)(nil)
	_ mux.KeySender     = (*Driver)(nil)
	_ mux.Submitter     = (*Driver)(nil)
	_ mux.BatchCapturer = (*Driver)(nil)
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

	opts := d.ListOptions
	if opts.Processes == nil {
		opts.Processes = processes
	}

	return ListPanesWithOptions(ctx, opts)
}

func hasTernProcess(processes []mux.Process) bool {
	for _, process := range processes {
		if isTernBinary(process.Name) {
			return true
		}

		if len(process.Args) > 0 && isTernBinary(process.Args[0]) {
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

func (d Driver) CapturePanes(ctx context.Context, panes []mux.Pane) []mux.ScreenCapture {
	captures := make([]mux.ScreenCapture, len(panes))
	if len(panes) == 0 {
		return captures
	}

	workers := min(maxConcurrentCaptures, len(panes))
	if workers <= 1 {
		for i, pane := range panes {
			captures[i].Snapshot, captures[i].Err = d.CapturePane(ctx, pane)
		}

		return captures
	}

	jobs := make(chan int, len(panes))
	for i := range panes {
		jobs <- i
	}

	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for idx := range jobs {
				if ctx.Err() != nil {
					captures[idx].Err = ctx.Err()
					continue
				}

				captures[idx].Snapshot, captures[idx].Err = d.CapturePane(ctx, panes[idx])
			}
		}()
	}

	wg.Wait()

	return captures
}

func (d Driver) Presence(
	ctx context.Context,
	location registry.Location,
) (registry.Presence, error) {
	if location.Kind != registry.MultiplexerTern || location.PaneID == "" {
		return registry.PresenceUnknown, nil
	}

	opts := d.ListOptions
	if location.ServerID != "" {
		opts.ServerID = location.ServerID
	}

	panes, err := ListPanesWithOptions(ctx, opts)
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

func (d Driver) SendKeys(
	ctx context.Context,
	serverIdentity string,
	paneID string,
	keys ...string,
) error {
	if paneID == "" {
		return errPaneRequired
	}

	if len(keys) == 0 {
		return nil
	}

	normalized := make([]string, len(keys))
	for i, key := range keys {
		normalized[i] = NormalizeKey(key)
	}

	tail := make([]string, 0, len(normalized)+1)
	tail = append(tail, "keys")
	tail = append(tail, normalized...)

	return d.runSend(ctx, serverIdentity, paneID, "send keys", tail)
}

func (d Driver) SubmitText(
	ctx context.Context,
	serverIdentity string,
	paneID string,
	text string,
) error {
	if paneID == "" {
		return errPaneRequired
	}

	if text != "" {
		if err := d.runSend(
			ctx,
			serverIdentity,
			paneID,
			"submit text",
			[]string{"text", text},
		); err != nil {
			return err
		}
	}

	return d.runSend(ctx, serverIdentity, paneID, "submit enter", []string{"keys", "enter"})
}

func (d Driver) runSend(
	ctx context.Context,
	serverIdentity string,
	paneID string,
	action string,
	tail []string,
) error {
	run, ok := resolveRunner(d.ListOptions.Run, d.ListOptions.LookPath)
	if !ok {
		return errExecutableNotFound
	}

	server := serverIdentity
	if server == "" {
		server = d.ListOptions.ServerID
	}

	env := envForServer(server)

	args := make([]string, 0, len(tail)+2)
	args = append(args, "send", paneID)
	args = append(args, tail...)

	_, err := run(ctx, env, args...)
	if err == nil {
		return nil
	}

	if !isMissingBlockError(err) {
		return fmt.Errorf("tern %s %s: %w", action, paneID, err)
	}

	// The pane may live in a secondary Tern window; check other window keys.
	inspectRaw, inspectErr := run(ctx, env, "inspect", "--json")
	if inspectErr != nil {
		return fmt.Errorf("tern %s %s: %w", action, paneID, err)
	}

	payload, decodeErr := decodeInspect(inspectRaw)
	if decodeErr != nil {
		return fmt.Errorf("tern %s %s: %w", action, paneID, err)
	}

	for _, windowKey := range distinctWindowKeys(payload.Clients) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("tern %s %s: %w", action, paneID, err)
		}

		winArgs := make([]string, 0, len(tail)+4)
		winArgs = append(winArgs, "send", paneID, "--window", windowKey)
		winArgs = append(winArgs, tail...)

		if _, retryErr := run(ctx, env, winArgs...); retryErr == nil {
			return nil
		}
	}

	return fmt.Errorf("tern %s %s: %w", action, paneID, err)
}
