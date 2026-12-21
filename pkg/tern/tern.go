// Package tern implements a multiplexer driver for Stencil Tern.
package tern

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	envTermProgram  = "TERM_PROGRAM"
	envPane         = "TERN_PANE"
	envPaneSocket   = "TERN_PANE_SOCKET"
	envWindowKey    = "TERN_WINDOW_KEY"
	envDaemonSocket = "TERN_DAEMON_SOCKET"

	commandTimeout    = 5 * time.Second
	maxProcessLookups = 4
)

var (
	errPaneRequired       = errors.New("tern pane is required")
	errInvalidInspectJSON = errors.New("invalid tern inspect output")
	errExecutableNotFound = errors.New("tern executable not found")
	errDaemonMismatch     = errors.New("tern daemon does not match active daemon")
)

// CommandRunner executes a tern CLI invocation and returns stdout.
type CommandRunner func(ctx context.Context, env map[string]string, args ...string) (string, error)

// ListOptions configures pane enumeration.
//
//exhaustruct:optional
type ListOptions struct {
	Run      CommandRunner
	LookPath func(string) (string, error)
	ServerID string
}

// CaptureOptions configures pane screen capture.
//
//exhaustruct:optional
type CaptureOptions struct {
	Run      CommandRunner
	LookPath func(string) (string, error)
}

type inspectPayload struct {
	Sessions []sessionItem `json:"sessions"`
	Panes    []inspectPane `json:"panes"`
}

type sessionItem struct {
	ID   json.Number `json:"id"`
	Name string      `json:"name"`
	Tabs []tabItem   `json:"tabs"`
}

type tabItem struct {
	ID     json.Number `json:"id"`
	Number int         `json:"number"`
	Name   *string     `json:"name"`
	Blocks []blockItem `json:"blocks"`
}

type blockItem struct {
	ID      json.Number `json:"id"`
	Title   string      `json:"title"`
	CWD     string      `json:"cwd"`
	Program string      `json:"program"`
	Browser string      `json:"browser"`
	Exited  any         `json:"exited"`
	Live    bool        `json:"live"`
}

type inspectPane struct {
	Pane    json.Number `json:"pane"`
	Program string      `json:"program"`
	CWD     string      `json:"cwd"`
	Title   string      `json:"title"`
	Exited  any         `json:"exited"`
	OMPFile *string     `json:"omp_session_file"`
	QuietMS int64       `json:"quiet_ms"`
	Working bool        `json:"working"`
}

type processPayload struct {
	Pane       json.Number `json:"pane"`
	Child      processItem `json:"child"`
	Group      int         `json:"group"`
	Foreground processItem `json:"foreground"`
}

type processItem struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	CWD  *string  `json:"cwd"`
}

type surfaceCapture struct {
	Block json.Number `json:"block"`
	Text  *string     `json:"text"`
}

// FindExecutable locates the tern CLI binary, preferring tern.com on Windows.
func FindExecutable(lookPath func(string) (string, error)) (string, bool) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	if path, err := lookPath("tern"); err == nil && path != "" {
		return path, true
	}

	for _, candidate := range wellKnownPaths() {
		if path, err := lookPath(candidate); err == nil && path != "" {
			return path, true
		}

		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}

	return "", false
}

func wellKnownPaths() []string {
	if runtime.GOOS == "windows" {
		var paths []string
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			paths = append(
				paths,
				filepath.Join(local, "Programs", "Tern", "tern.com"),
				filepath.Join(local, "Programs", "Tern", "tern.exe"),
			)
		}

		if home, err := os.UserHomeDir(); err == nil && home != "" {
			paths = append(
				paths,
				filepath.Join(home, ".tern", "bin", "tern.com"),
				filepath.Join(home, ".tern", "bin", "tern.exe"),
			)
		}

		return paths
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return []string{filepath.Join(home, ".local", "bin", "tern")}
	}

	return nil
}

// DefaultServerID returns the canonical daemon endpoint identifier for Tern.
func DefaultServerID(env func(string) string) string {
	if env == nil {
		env = os.Getenv
	}

	if socket := strings.TrimSpace(env(envPaneSocket)); socket != "" {
		return socket
	}

	if socket := strings.TrimSpace(env(envDaemonSocket)); socket != "" {
		return socket
	}

	if runtime.GOOS == "windows" {
		if user := cmp.Or(
			strings.TrimSpace(env("USERNAME")),
			strings.TrimSpace(env("USER")),
		); user != "" {
			return `\\.\pipe\tern-` + user
		}
	}

	if runtimeDir := strings.TrimSpace(env("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "tern", "daemon.sock")
	}

	return "default"
}

func locationFromEnv(env func(string) string) registry.Location {
	pane := strings.TrimSpace(env(envPane))
	if pane == "" || !isValidID(pane) {
		return registry.Location{}
	}

	return registry.Location{
		Kind:            registry.MultiplexerTern,
		ServerID:        DefaultServerID(env),
		SessionID:       "",
		SessionName:     "",
		WorkspaceID:     "",
		WorkspaceName:   "",
		TabID:           "",
		TabIndex:        "",
		TabName:         "",
		WindowID:        "",
		WindowIndex:     "",
		WindowName:      "",
		PaneID:          pane,
		PaneIndex:       "",
		PaneCurrentPath: "",
		PanePID:         0,
		PaneTTY:         "",
		ClientTTY:       "",
	}
}

func isValidID(value string) bool {
	if value == "" || len(value) > 20 {
		return false
	}

	_, err := strconv.ParseUint(value, 10, 64)

	return err == nil
}

func targetSelector(sessionID string, paneID string) string {
	if sessionID != "" {
		return sessionID + "/" + paneID
	}

	return paneID
}

// ListPanes enumerates live Tern terminal blocks.
func ListPanes(ctx context.Context) ([]mux.Pane, error) {
	return ListPanesWithOptions(ctx, ListOptions{})
}

// ListPanesWithOptions enumerates live Tern terminal blocks using opts.
func ListPanesWithOptions(ctx context.Context, opts ListOptions) ([]mux.Pane, error) {
	run := opts.Run
	if run == nil {
		bin, ok := FindExecutable(opts.LookPath)
		if !ok {
			return nil, nil
		}

		run = commandRunner(bin)
	}

	raw, err := run(ctx, nil, "inspect", "--json")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}

		// When no Tern daemon is running, report no panes instead of failing discovery.
		if opts.Run == nil {
			return nil, nil
		}

		return nil, fmt.Errorf("tern inspect: %w", err)
	}

	payload, err := decodeInspect(raw)
	if err != nil {
		return nil, err
	}

	serverID := opts.ServerID
	if serverID == "" {
		serverID = DefaultServerID(os.Getenv)
	}

	panes := collectInspectPanes(payload, serverID)

	populateProcesses(ctx, run, panes)

	return panes, nil
}

func collectInspectPanes(payload inspectPayload, serverID string) []mux.Pane {
	paneDetails := make(map[string]inspectPane, len(payload.Panes))
	for _, p := range payload.Panes {
		if id := p.Pane.String(); id != "" {
			paneDetails[id] = p
		}
	}

	var panes []mux.Pane

	for _, session := range payload.Sessions {
		panes = appendSessionPanes(panes, session, serverID, paneDetails)
	}

	return panes
}

func appendSessionPanes(
	panes []mux.Pane,
	session sessionItem,
	serverID string,
	paneDetails map[string]inspectPane,
) []mux.Pane {
	sid := session.ID.String()

	for _, tab := range session.Tabs {
		panes = appendTabPanes(panes, sid, session.Name, tab, serverID, paneDetails)
	}

	return panes
}

func appendTabPanes(
	panes []mux.Pane,
	sessionID string,
	sessionName string,
	tab tabItem,
	serverID string,
	paneDetails map[string]inspectPane,
) []mux.Pane {
	tid := tab.ID.String()

	tabName := ""
	if tab.Name != nil {
		tabName = *tab.Name
	}

	tabIndex := ""
	if tab.Number > 0 {
		tabIndex = strconv.Itoa(tab.Number)
	}

	for _, block := range tab.Blocks {
		if block.Browser != "" || !block.Live || block.Exited != nil {
			continue
		}

		bid := block.ID.String()
		if bid == "" {
			continue
		}

		detail := paneDetails[bid]
		cwd := cmp.Or(block.CWD, detail.CWD)
		title := cmp.Or(block.Title, detail.Title)
		program := cmp.Or(block.Program, detail.Program)

		panes = append(panes, mux.Pane{
			Location: registry.Location{
				Kind:            registry.MultiplexerTern,
				ServerID:        serverID,
				SessionID:       sessionID,
				SessionName:     sessionName,
				WorkspaceID:     "",
				WorkspaceName:   "",
				TabID:           tid,
				TabIndex:        tabIndex,
				TabName:         tabName,
				WindowID:        "",
				WindowIndex:     "",
				WindowName:      "",
				PaneID:          bid,
				PaneIndex:       "",
				PaneCurrentPath: cwd,
				PanePID:         0,
				PaneTTY:         "",
				ClientTTY:       "",
			},
			Command: program,
			CWD:     cwd,
			Title:   title,
		})
	}

	return panes
}

func populateProcesses(ctx context.Context, run CommandRunner, panes []mux.Pane) {
	if len(panes) == 0 {
		return
	}

	workers := min(maxProcessLookups, len(panes))
	if workers <= 1 {
		for i := range panes {
			lookupPaneProcess(ctx, run, &panes[i])
		}

		return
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
					return
				}

				lookupPaneProcess(ctx, run, &panes[idx])
			}
		}()
	}

	wg.Wait()
}

func lookupPaneProcess(ctx context.Context, run CommandRunner, pane *mux.Pane) {
	selector := targetSelector(pane.Location.SessionID, pane.Location.PaneID)

	procRaw, procErr := run(ctx, nil, "process", selector, "--json")
	if procErr != nil {
		return
	}

	if refs, pid, fgCWD := decodeProcess(procRaw); len(refs) > 0 {
		pane.Processes = refs

		pane.Location.PanePID = pid
		if fgCWD != "" {
			pane.CWD = fgCWD
			pane.Location.PaneCurrentPath = fgCWD
		}
	}
}

// CapturePane captures visible text (including TSP surface text) from a Tern block.
func CapturePane(ctx context.Context, pane mux.Pane) (mux.ScreenSnapshot, error) {
	return CapturePaneWithOptions(ctx, pane, CaptureOptions{})
}

// CapturePaneWithOptions captures visible text from a Tern block using opts.
func CapturePaneWithOptions(
	ctx context.Context,
	pane mux.Pane,
	opts CaptureOptions,
) (mux.ScreenSnapshot, error) {
	if pane.Location.Kind != registry.MultiplexerTern || pane.Location.PaneID == "" {
		return mux.ScreenSnapshot{}, errPaneRequired
	}

	run := opts.Run
	if run == nil {
		bin, ok := FindExecutable(opts.LookPath)
		if !ok {
			return mux.ScreenSnapshot{}, errExecutableNotFound
		}

		run = commandRunner(bin)
	}

	target := targetSelector(pane.Location.SessionID, pane.Location.PaneID)

	raw, err := run(ctx, nil, "capture", target, "--surfaces")
	if err != nil {
		return mux.ScreenSnapshot{}, fmt.Errorf("tern capture %s: %w", target, err)
	}

	return mux.ScreenSnapshot{
		Text:  ExtractSurfaceText(raw),
		Title: pane.Title,
	}, nil
}

// ExtractSurfaceText unwraps Tern's `--surfaces` JSON envelope when present.
func ExtractSurfaceText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return raw
	}

	var envelope surfaceCapture

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()

	if err := dec.Decode(&envelope); err != nil || envelope.Text == nil {
		return raw
	}

	return *envelope.Text
}

// NormalizeKey maps common key names (e.g. tmux symbols) to Tern `send keys` chords.
func NormalizeKey(key string) string {
	switch key {
	case "Enter", "enter":
		return "enter"
	case "Escape", "escape", "Esc", "esc":
		return "escape"
	case "C-c", "c-c", "ctrl+c", "Ctrl+c", "Ctrl+C", "ctrl-c":
		return "ctrl+c"
	case "C-u", "c-u", "ctrl+u", "Ctrl+u", "Ctrl+U", "ctrl-u":
		return "ctrl+u"
	case "C-d", "c-d", "ctrl+d", "Ctrl+d", "Ctrl+D", "ctrl-d":
		return "ctrl+d"
	case "C-l", "c-l", "ctrl+l", "Ctrl+l", "Ctrl+L", "ctrl-l":
		return "ctrl+l"
	default:
		return key
	}
}

func decodeInspect(raw string) (inspectPayload, error) {
	var payload inspectPayload

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()

	if err := dec.Decode(&payload); err != nil {
		return inspectPayload{}, fmt.Errorf("%w: %w", errInvalidInspectJSON, err)
	}

	if payload.Sessions == nil {
		return inspectPayload{}, errInvalidInspectJSON
	}

	return payload, nil
}

func decodeProcess(raw string) ([]mux.ProcessRef, int, string) {
	var payload processPayload

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()

	if err := dec.Decode(&payload); err != nil {
		return nil, 0, ""
	}

	var refs []mux.ProcessRef

	fgCWD := ""

	if payload.Foreground.PID > 0 {
		if payload.Foreground.CWD != nil {
			fgCWD = *payload.Foreground.CWD
		}

		refs = append(refs, mux.ProcessRef{
			PID:            payload.Foreground.PID,
			ProcessGroupID: payload.Group,
			Command:        processCommand(payload.Foreground),
			CWD:            fgCWD,
		})
	}

	if payload.Child.PID > 0 && payload.Child.PID != payload.Foreground.PID {
		childCWD := ""
		if payload.Child.CWD != nil {
			childCWD = *payload.Child.CWD
		}

		refs = append(refs, mux.ProcessRef{
			PID:            payload.Child.PID,
			ProcessGroupID: payload.Group,
			Command:        processCommand(payload.Child),
			CWD:            childCWD,
		})
	}

	panePID := payload.Child.PID
	if panePID <= 0 {
		panePID = payload.Foreground.PID
	}

	return refs, panePID, fgCWD
}

func processCommand(item processItem) string {
	if len(item.Argv) > 0 {
		return strings.Join(item.Argv, " ")
	}

	return item.Name
}

func commandRunner(bin string) CommandRunner {
	return func(ctx context.Context, env map[string]string, args ...string) (string, error) {
		runCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, bin, args...)

		cmd.Stdin = nil
		if len(env) > 0 {
			cmd.Env = os.Environ()
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}

		var stdout, stderr bytes.Buffer

		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		if err := cmd.Run(); err != nil {
			errText := strings.TrimSpace(stderr.String())
			if errText != "" {
				return stdout.String(), fmt.Errorf("%w: %s", err, errText)
			}

			return stdout.String(), err
		}

		return stdout.String(), nil
	}
}
