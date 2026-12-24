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

	commandTimeout        = 5 * time.Second
	maxProcessLookups     = 4
	maxConcurrentCaptures = 4
)

var (
	errPaneRequired       = errors.New("tern pane is required")
	errInvalidInspectJSON = errors.New("invalid tern inspect output")
	errInvalidCaptureJSON = errors.New("invalid tern capture output")
	errExecutableNotFound = errors.New("tern executable not found")
)

// CommandRunner executes a tern CLI invocation and returns stdout.
type CommandRunner func(ctx context.Context, env map[string]string, args ...string) (string, error)

// ListOptions configures pane enumeration.
//
//exhaustruct:optional
type ListOptions struct {
	Run       CommandRunner
	LookPath  func(string) (string, error)
	ServerID  string
	Processes []mux.Process
}

// CaptureOptions configures pane screen capture.
//
//exhaustruct:optional
type CaptureOptions struct {
	Run      CommandRunner
	LookPath func(string) (string, error)
}

type inspectPayload struct {
	Sessions []sessionItem   `json:"sessions"`
	Panes    []inspectPane   `json:"panes"`
	Clients  []inspectClient `json:"clients"`
}

type inspectClient struct {
	Kind   string `json:"kind"`
	Window string `json:"window"`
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

// FindExecutable locates the tern CLI binary, falling back to well-known paths
// (tern.com before tern.exe on Windows).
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
		return []string{
			filepath.Join(home, ".local", "bin", "tern"),
			filepath.Join(home, ".local", "opt", "tern", "tern"),
		}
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

	if runtime.GOOS == "darwin" {
		home := strings.TrimSpace(env("HOME"))
		if home == "" {
			if resolved, err := os.UserHomeDir(); err == nil {
				home = resolved
			}
		}

		if home != "" {
			return filepath.Join(home, "Library", "Application Support", "Tern", "daemon.sock")
		}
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
		WorkspaceID:     strings.TrimSpace(env(envWindowKey)),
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

func isBlockExited(exited any) bool {
	switch v := exited.(type) {
	case nil:
		return false
	case bool:
		return v
	default:
		return true
	}
}

func targetSelector(sessionID string, paneID string) string {
	if sessionID != "" {
		return sessionID + "/" + paneID
	}

	return paneID
}

func isTernBinary(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return base == "tern" || base == "tern.exe" || base == "tern.com"
}

func discoverServers(explicit string, processes []mux.Process) []string {
	var servers []string

	add := func(socket string) {
		socket = strings.TrimSpace(socket)
		if socket == "" {
			return
		}

		for _, existing := range servers {
			if registry.PathsEqual(existing, socket) {
				return
			}
		}

		servers = append(servers, socket)
	}

	if explicit != "" {
		add(explicit)
		return servers
	}

	add(DefaultServerID(os.Getenv))

	for _, process := range processes {
		if socket, ok := daemonSocketFromArgs(process.Args); ok {
			add(socket)
		}
	}

	return servers
}

func daemonSocketFromArgs(args []string) (string, bool) {
	if len(args) < 3 || !isTernBinary(args[0]) || args[1] != "daemon" {
		return "", false
	}

	for i := 2; i < len(args); i++ {
		if args[i] == "--socket" && i+1 < len(args) {
			return args[i+1], true
		}

		if val, ok := strings.CutPrefix(args[i], "--socket="); ok {
			return val, true
		}
	}

	return "", false
}

func envForServer(serverID string) map[string]string {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" || serverID == "default" {
		return nil
	}

	return map[string]string{envDaemonSocket: serverID}
}

// ListPanes enumerates live Tern terminal blocks.
func ListPanes(ctx context.Context) ([]mux.Pane, error) {
	return ListPanesWithOptions(ctx, ListOptions{})
}

type server struct {
	run               CommandRunner
	env               map[string]string
	id                string
	ignoreUnavailable bool
}

func resolveRunner(run CommandRunner, lookPath func(string) (string, error)) (CommandRunner, bool) {
	if run != nil {
		return run, true
	}

	bin, ok := FindExecutable(lookPath)
	if !ok {
		return nil, false
	}

	return commandRunner(bin), true
}

// ListPanesWithOptions enumerates live Tern terminal blocks using opts.
func ListPanesWithOptions(ctx context.Context, opts ListOptions) ([]mux.Pane, error) {
	run, ok := resolveRunner(opts.Run, opts.LookPath)
	if !ok {
		return nil, nil
	}

	servers := discoverServers(opts.ServerID, opts.Processes)
	defaultServer := DefaultServerID(os.Getenv)

	var (
		allPanes []mux.Pane
		listErrs []error
	)

	for _, serverID := range servers {
		var env map[string]string
		if opts.ServerID != "" || !registry.PathsEqual(serverID, defaultServer) {
			env = envForServer(serverID)
		}

		server := server{
			run:               run,
			env:               env,
			id:                serverID,
			ignoreUnavailable: opts.Run == nil,
		}

		panes, err := server.listPanes(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}

			listErrs = append(listErrs, err)

			continue
		}

		allPanes = append(allPanes, panes...)
	}

	if len(allPanes) == 0 && len(listErrs) > 0 {
		return nil, errors.Join(listErrs...)
	}

	return allPanes, errors.Join(listErrs...)
}

func (s server) listPanes(ctx context.Context) ([]mux.Pane, error) {
	raw, err := s.run(ctx, s.env, "inspect", "--json")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}

		// When no Tern daemon is running, report no panes instead of failing discovery.
		if s.ignoreUnavailable {
			return nil, nil
		}

		return nil, fmt.Errorf("tern inspect: %w", err)
	}

	payload, err := decodeInspect(raw)
	if err != nil {
		return nil, err
	}

	windowKeys := distinctWindowKeys(payload.Clients)

	var panes []mux.Pane

	if len(windowKeys) <= 1 {
		windowKey := ""
		if len(windowKeys) == 1 {
			windowKey = windowKeys[0]
		}

		panes = collectInspectPanes(payload, s.id, windowKey)
	} else {
		panes, err = s.listWindowPanes(ctx, windowKeys)
		if err != nil {
			return nil, err
		}
	}

	s.populateProcesses(ctx, panes)

	return panes, nil
}

func (s server) listWindowPanes(
	ctx context.Context,
	windowKeys []string,
) ([]mux.Pane, error) {
	var panes []mux.Pane

	seen := make(map[string]struct{})

	for _, windowKey := range windowKeys {
		windowRaw, windowErr := s.run(ctx, s.env, "inspect", "--window", windowKey, "--json")
		if windowErr != nil {
			if errors.Is(windowErr, context.Canceled) ||
				errors.Is(windowErr, context.DeadlineExceeded) {
				return nil, windowErr
			}

			continue
		}

		windowPayload, decodeErr := decodeInspect(windowRaw)
		if decodeErr != nil {
			continue
		}

		for _, pane := range collectInspectPanes(windowPayload, s.id, windowKey) {
			if _, exists := seen[pane.Location.PaneID]; exists {
				continue
			}

			seen[pane.Location.PaneID] = struct{}{}
			panes = append(panes, pane)
		}
	}

	return panes, nil
}

func distinctWindowKeys(clients []inspectClient) []string {
	var keys []string

	seen := make(map[string]struct{})

	for _, client := range clients {
		if client.Kind != "window" {
			continue
		}

		if _, exists := seen[client.Window]; exists {
			continue
		}

		seen[client.Window] = struct{}{}
		keys = append(keys, client.Window)
	}

	return keys
}

func collectInspectPanes(payload inspectPayload, serverID string, windowKey string) []mux.Pane {
	paneDetails := make(map[string]inspectPane, len(payload.Panes))
	for _, p := range payload.Panes {
		if id := p.Pane.String(); id != "" {
			paneDetails[id] = p
		}
	}

	var panes []mux.Pane

	for _, session := range payload.Sessions {
		panes = appendSessionPanes(panes, session, serverID, windowKey, paneDetails)
	}

	return panes
}

func appendSessionPanes(
	panes []mux.Pane,
	session sessionItem,
	serverID string,
	windowKey string,
	paneDetails map[string]inspectPane,
) []mux.Pane {
	sessionID := session.ID.String()

	for _, tab := range session.Tabs {
		panes = appendTabPanes(
			panes,
			sessionID,
			session.Name,
			tab,
			serverID,
			windowKey,
			paneDetails,
		)
	}

	return panes
}

func appendTabPanes(
	panes []mux.Pane,
	sessionID string,
	sessionName string,
	tab tabItem,
	serverID string,
	windowKey string,
	paneDetails map[string]inspectPane,
) []mux.Pane {
	tabID := tab.ID.String()

	tabName := ""
	if tab.Name != nil {
		tabName = *tab.Name
	}

	tabIndex := ""
	if tab.Number > 0 {
		tabIndex = strconv.Itoa(tab.Number)
	}

	for _, block := range tab.Blocks {
		if block.Browser != "" || !block.Live || isBlockExited(block.Exited) {
			continue
		}

		blockID := block.ID.String()
		if blockID == "" {
			continue
		}

		detail := paneDetails[blockID]
		cwd := cmp.Or(block.CWD, detail.CWD)
		title := cmp.Or(block.Title, detail.Title)
		program := cmp.Or(block.Program, detail.Program)

		panes = append(panes, mux.Pane{
			Location: registry.Location{
				Kind:            registry.MultiplexerTern,
				ServerID:        serverID,
				SessionID:       sessionID,
				SessionName:     sessionName,
				WorkspaceID:     windowKey,
				WorkspaceName:   "",
				TabID:           tabID,
				TabIndex:        tabIndex,
				TabName:         tabName,
				WindowID:        "",
				WindowIndex:     "",
				WindowName:      "",
				PaneID:          blockID,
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

func (s server) populateProcesses(ctx context.Context, panes []mux.Pane) {
	if len(panes) == 0 {
		return
	}

	workers := min(maxProcessLookups, len(panes))
	if workers <= 1 {
		for i := range panes {
			s.populatePaneProcess(ctx, &panes[i])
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

				s.populatePaneProcess(ctx, &panes[idx])
			}
		}()
	}

	wg.Wait()
}

func (s server) populatePaneProcess(ctx context.Context, pane *mux.Pane) {
	selector := targetSelector(pane.Location.SessionID, pane.Location.PaneID)

	args := []string{"process", selector}
	if pane.Location.WorkspaceID != "" {
		args = append(args, "--window", pane.Location.WorkspaceID)
	}

	args = append(args, "--json")

	processRaw, processErr := s.run(ctx, s.env, args...)
	if processErr != nil {
		return
	}

	if refs, pid, foregroundCWD := decodeProcess(processRaw); len(refs) > 0 {
		pane.Processes = refs

		pane.Location.PanePID = pid
		if foregroundCWD != "" {
			pane.CWD = foregroundCWD
			pane.Location.PaneCurrentPath = foregroundCWD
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

	run, ok := resolveRunner(opts.Run, opts.LookPath)
	if !ok {
		return mux.ScreenSnapshot{}, errExecutableNotFound
	}

	target := targetSelector(pane.Location.SessionID, pane.Location.PaneID)
	env := envForServer(pane.Location.ServerID)

	args := []string{"capture", target}
	if pane.Location.WorkspaceID != "" {
		args = append(args, "--window", pane.Location.WorkspaceID)
	}

	args = append(args, "--surfaces", "--json")

	raw, err := run(ctx, env, args...)
	if err != nil {
		return mux.ScreenSnapshot{}, fmt.Errorf("tern capture %s: %w", target, err)
	}

	text, err := decodeSurfaceCapture(raw)
	if err != nil {
		return mux.ScreenSnapshot{}, fmt.Errorf("tern capture %s: %w", target, err)
	}

	return mux.ScreenSnapshot{
		Text:  text,
		Title: pane.Title,
	}, nil
}

func decodeSurfaceCapture(raw string) (string, error) {
	var envelope surfaceCapture

	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.UseNumber()

	if err := dec.Decode(&envelope); err != nil {
		return "", fmt.Errorf("%w: %w", errInvalidCaptureJSON, err)
	}

	if envelope.Text == nil {
		return "", nil
	}

	return *envelope.Text, nil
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

	foregroundCWD := ""

	if payload.Foreground.PID > 0 {
		if payload.Foreground.CWD != nil {
			foregroundCWD = *payload.Foreground.CWD
		}

		refs = append(refs, mux.ProcessRef{
			PID:            payload.Foreground.PID,
			ProcessGroupID: payload.Group,
			Command:        processCommand(payload.Foreground),
			CWD:            foregroundCWD,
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

	return refs, panePID, foregroundCWD
}

func processCommand(item processItem) string {
	if len(item.Argv) > 0 {
		return strings.Join(item.Argv, " ")
	}

	return item.Name
}

func isMissingBlockError(err error) bool {
	if err == nil {
		return false
	}

	lower := strings.ToLower(err.Error())

	return strings.Contains(lower, "no block") || strings.Contains(lower, "not found")
}

func commandRunner(bin string) CommandRunner {
	return func(ctx context.Context, env map[string]string, args ...string) (string, error) {
		runCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = nil

		cmd.Env = mergeEnv(os.Environ(), env)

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

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}

		if isScopeEnv(k) {
			continue
		}

		if envHasKey(overrides, k) {
			continue
		}

		out = append(out, entry)
	}

	for k, v := range overrides {
		out = append(out, k+"="+v)
	}

	return out
}

func isScopeEnv(key string) bool {
	for _, scoped := range []string{envPane, envPaneSocket, envWindowKey} {
		if key == scoped || (runtime.GOOS == "windows" && strings.EqualFold(key, scoped)) {
			return true
		}
	}

	return false
}

func envHasKey(values map[string]string, key string) bool {
	if _, ok := values[key]; ok {
		return true
	}

	if runtime.GOOS != "windows" {
		return false
	}

	for k := range values {
		if strings.EqualFold(k, key) {
			return true
		}
	}

	return false
}
