//go:build !windows

package launch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/terminal"

	gotmux "github.com/zigai/gotmux/tmux"
)

var (
	errNoTerminalArgv = errors.New("terminal program is empty")
	errTerminalPanes  = errors.New("terminal session must have exactly one pane")
	errEmptyText      = errors.New("terminal text must not be empty")
)

// Terminal is a harness running in a private tmux server.
type Terminal struct {
	server    *gotmux.Server
	pane      gotmux.Pane
	tmux      string
	socket    string
	directory string
	closed    bool
}

func (h *Harness) StartTerminal(
	ctx context.Context,
	prompt string,
	size gotmux.Size,
) (*Terminal, error) {
	args, err := h.InteractiveArgs(prompt)
	if err != nil {
		return nil, err
	}

	envPath, err := exec.LookPath("env")
	if err != nil {
		return nil, fmt.Errorf("resolve env: %w", err)
	}

	paneEnv := make([]string, 0, len(h.Env))
	for _, entry := range h.Env {
		if strings.HasPrefix(entry, "TERM=") {
			continue
		}

		paneEnv = append(paneEnv, entry)
	}

	argv := append(
		[]string{
			"/bin/sh",
			"-c",
			`env="$1"; shift; exec "$env" -i TERM="$TERM" TERM_PROGRAM="$TERM_PROGRAM" ` +
				`TERM_PROGRAM_VERSION="$TERM_PROGRAM_VERSION" TMUX="$TMUX" TMUX_PANE="$TMUX_PANE" "$@"`,
			"aht-terminal",
			envPath,
		},
		paneEnv...,
	)
	argv = append(argv, h.Executable)
	argv = append(argv, args...)

	return startTerminal(ctx, argv, h.Work, size)
}

func (t *Terminal) Pane() gotmux.Pane {
	return t.pane
}

func (t *Terminal) Socket() string {
	return t.socket
}

func (t *Terminal) AttachCommand() []string {
	return []string{t.tmux, "-S", t.socket, "attach"}
}

func (t *Terminal) Capture(ctx context.Context) (string, error) {
	screen, err := t.pane.Capture(ctx, gotmux.CaptureOptions{})
	if err != nil {
		return "", fmt.Errorf("capture terminal: %w", err)
	}

	return string(screen), nil
}

// SendText types text literally, without a trailing Enter.
func (t *Terminal) SendText(ctx context.Context, text string) error {
	if err := t.pane.SendText(ctx, text); err != nil {
		return fmt.Errorf("send text to terminal: %w", err)
	}

	return nil
}

func (t *Terminal) SendKeys(ctx context.Context, keys ...gotmux.Key) error {
	if err := t.pane.SendKeys(ctx, keys...); err != nil {
		return fmt.Errorf("send keys to terminal: %w", err)
	}

	return nil
}

func (t *Terminal) WaitForText(ctx context.Context, text string) (string, error) {
	if text == "" {
		return "", errEmptyText
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		screen, err := t.Capture(ctx)
		if err != nil && ctx.Err() == nil {
			return "", err
		}

		if err == nil && strings.Contains(screen, text) {
			return screen, nil
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf(
				"wait for terminal text %q: %w; last capture:\n%s",
				text,
				ctx.Err(),
				screen,
			)
		case <-ticker.C:
		}
	}
}

func (t *Terminal) Exited(ctx context.Context) (bool, error) {
	info, err := t.pane.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("inspect terminal pane: %w", err)
	}

	return info.Dead, nil
}

func (t *Terminal) Close(ctx context.Context) error {
	if t.closed {
		return nil
	}

	if err := t.server.Kill(ctx); err != nil && !errors.Is(err, gotmux.ErrNoServer) {
		return fmt.Errorf("stop terminal server (socket %s): %w", t.socket, err)
	}

	if err := t.waitForExit(ctx); err != nil {
		return fmt.Errorf("terminal server did not exit (socket %s): %w", t.socket, err)
	}

	if err := os.RemoveAll(t.directory); err != nil {
		return fmt.Errorf("remove terminal directory: %w", err)
	}

	t.closed = true

	return nil
}

func (t *Terminal) start(ctx context.Context, argv []string, dir string, size gotmux.Size) error {
	session, err := t.server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    "harness",
		Dir:     dir,
		Size:    size,
		Program: gotmux.Exec("/bin/sh"),
	})
	if err != nil {
		return fmt.Errorf("start terminal session: %w", err)
	}

	panes, err := session.Panes(ctx)
	if err != nil {
		return fmt.Errorf("list terminal panes: %w", err)
	}

	if len(panes) != 1 {
		return fmt.Errorf("%w: found %d", errTerminalPanes, len(panes))
	}

	t.pane = panes[0].Handle()
	if err := t.pane.Options().SetRemainOnExit(ctx, gotmux.RemainOnExitOn); err != nil {
		return fmt.Errorf("keep terminal pane after exit: %w", err)
	}

	if err := t.pane.Respawn(ctx, gotmux.RespawnOptions{
		Dir:         dir,
		Program:     gotmux.Exec(argv[0], argv[1:]...),
		KillRunning: true,
	}); err != nil {
		return fmt.Errorf("start terminal program: %w", err)
	}

	return nil
}

func (t *Terminal) waitForExit(ctx context.Context) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		_, err := t.server.Probe(ctx)
		if errors.Is(err, gotmux.ErrNoServer) {
			return nil
		}

		select {
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("wait for terminal server exit: %w", ctx.Err()), err)
		case <-ticker.C:
		}
	}
}

func startTerminal(
	ctx context.Context,
	argv []string,
	dir string,
	size gotmux.Size,
) (*Terminal, error) {
	if len(argv) == 0 {
		return nil, errNoTerminalArgv
	}

	tmuxPath, err := terminal.FindExecutable()
	if err != nil {
		return nil, fmt.Errorf("resolve terminal tmux: %w", err)
	}

	directory, err := terminal.CreateSocketDir("aht-launch-tmux-")
	if err != nil {
		return nil, fmt.Errorf("create terminal directory: %w", err)
	}

	socket := filepath.Join(directory, "tmux.sock")

	server, err := gotmux.New(gotmux.Config{
		Binary:     tmuxPath,
		SocketPath: socket,
		ConfigFile: "/dev/null",
		Env:        terminalEnvironment(),
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("configure tmux: %w", err), os.RemoveAll(directory))
	}

	term := &Terminal{
		server:    server,
		pane:      gotmux.Pane{},
		tmux:      tmuxPath,
		socket:    socket,
		directory: directory,
		closed:    false,
	}
	if err := term.start(ctx, argv, dir, size); err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), strayTermGrace)
		defer cancel()

		return nil, errors.Join(err, term.Close(closeCtx))
	}

	return term, nil
}

func terminalEnvironment() []string {
	return []string{"LANG=C.UTF-8", "PATH=" + os.Getenv("PATH"), "SHELL=/bin/sh"}
}
