//go:build !windows

package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	programStateField = "program_state"
	programAppField   = "program_name"
	programKindField  = "program_kind"
)

var (
	ErrNotInTmux         = errors.New("not inside tmux")
	errMissingTmuxPaneID = errors.New("missing tmux pane id")
)

type Pane struct {
	Location registry.Location
	PanePID  int
	PaneTTY  string
	// Program is the pane's own OSC 7501 record. Servers that do not keep
	// program status records leave it nil.
	//exhaustruct:optional
	Program *mux.ProgramStatus
}

type Env struct {
	TMUX     string
	TMUXPane string
}

//exhaustruct:optional
type ListOptions struct {
	Env Env
	// Processes is the current-user process snapshot searched for tmux
	// servers outside gotmux's standard socket directories. Nil lists
	// processes; an empty slice disables the search.
	Processes []mux.Process
	// SocketPaths overrides gotmux's standard socket discovery when non-nil.
	// An empty slice disables it for deterministic tests or explicit discovery.
	SocketPaths []string
}

func (p Pane) ToMuxPane() mux.Pane {
	location := p.Location
	location.PanePID = p.PanePID
	location.PaneTTY = p.PaneTTY

	processes := make([]mux.ProcessRef, 0, 1)
	if p.PanePID > 0 {
		processes = append(
			processes,
			mux.ProcessRef{PID: p.PanePID, ProcessGroupID: 0, Command: "", CWD: ""},
		)
	}

	return mux.Pane{
		Location:    location,
		Processes:   processes,
		ProcessTTY:  p.PaneTTY,
		Command:     "",
		CWD:         location.PaneCurrentPath,
		Title:       "",
		Activity:    nil,
		StateReason: "",
		Program:     p.Program,
	}
}

func Current(ctx context.Context) (registry.Location, error) {
	return CurrentWithEnv(ctx, Env{TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE")})
}

func CurrentWithEnv(ctx context.Context, env Env) (registry.Location, error) {
	if err := ctx.Err(); err != nil {
		return registry.Location{}, fmt.Errorf(
			"current tmux location: %w",
			err,
		)
	}

	if env.TMUX == "" && env.TMUXPane == "" {
		return registry.Location{}, ErrNotInTmux
	}

	info, err := gotmux.CurrentFrom(ctx, gotmux.TmuxVars{TMUX: env.TMUX, TMUXPane: env.TMUXPane})
	if err == nil {
		return locationFromCurrentInfo(info, tmuxServerSocket(env.TMUX)), nil
	}

	if contextErr := ctx.Err(); contextErr != nil {
		return registry.Location{}, fmt.Errorf(
			"current tmux location: %w",
			contextErr,
		)
	}

	if paneID := env.TMUXPane; paneID != "" {
		return locationFromEnv(env), nil
	}

	return registry.Location{}, fmt.Errorf(
		"current tmux location: %w",
		err,
	)
}

func ListPanes(ctx context.Context) ([]Pane, error) {
	return ListPanesWithOptions(ctx, ListOptions{
		Env: Env{TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE")},
	})
}

func PanePresence(ctx context.Context, location registry.Location) (registry.Presence, error) {
	if location.ServerID == "" || location.PaneID == "" {
		return registry.PresenceUnknown, nil
	}

	panes, err := queryServerPanesGotmux(ctx, serverSpec{Identity: location.ServerID})
	if errors.Is(err, gotmux.ErrNoServer) {
		return registry.PresenceGone, nil
	}

	if err != nil {
		return registry.PresenceUnknown, err
	}

	for _, pane := range panes {
		if pane.Location.PaneID == location.PaneID {
			return registry.PresenceLive, nil
		}
	}

	return registry.PresenceGone, nil
}

func ListPanesWithOptions(ctx context.Context, opts ListOptions) ([]Pane, error) {
	return listPanesWithOptions(ctx, opts, queryServerPanesGotmux)
}

func SendInterrupt(ctx context.Context, serverIdentity string, paneID string) error {
	return SendKeys(ctx, serverIdentity, paneID, string(gotmux.KeyCtrlC))
}

func SendKeys(ctx context.Context, serverIdentity string, paneID string, keys ...string) error {
	if strings.TrimSpace(paneID) == "" {
		return errMissingTmuxPaneID
	}

	if len(keys) == 0 {
		return nil
	}

	pane, err := resolvePaneHandle(serverIdentity, paneID)
	if err != nil {
		return err
	}

	tmuxKeys := make([]gotmux.Key, len(keys))
	for i, key := range keys {
		tmuxKeys[i] = gotmux.Key(key)
	}

	if err := pane.SendKeys(ctx, tmuxKeys...); err != nil {
		return fmt.Errorf("send tmux keys: %w", err)
	}

	return nil
}

func SubmitText(ctx context.Context, serverIdentity string, paneID string, text string) error {
	if strings.TrimSpace(paneID) == "" {
		return errMissingTmuxPaneID
	}

	if text == "" {
		return SendKeys(ctx, serverIdentity, paneID, string(gotmux.KeyEnter))
	}

	pane, err := resolvePaneHandle(serverIdentity, paneID)
	if err != nil {
		return err
	}

	if err := pane.Submit(ctx, text); err != nil {
		return fmt.Errorf("submit tmux text: %w", err)
	}

	return nil
}

func resolvePaneHandle(serverIdentity string, paneID string) (gotmux.Pane, error) {
	cfg, err := gotmuxConfigForIdentity(serverIdentity)
	if err != nil {
		return gotmux.Pane{}, err
	}

	server, err := gotmux.New(cfg)
	if err != nil {
		return gotmux.Pane{}, fmt.Errorf("init tmux server: %w", err)
	}

	pane, err := server.PaneHandle(gotmux.PaneID(paneID))
	if err != nil {
		return gotmux.Pane{}, fmt.Errorf("resolve tmux pane %s: %w", paneID, err)
	}

	return pane, nil
}

func listPanesWithOptions(
	ctx context.Context,
	opts ListOptions,
	query func(context.Context, serverSpec) ([]Pane, error),
) ([]Pane, error) {
	if opts.Processes == nil {
		processes, err := processinfo.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing tmux server processes: %w", err)
		}

		opts.Processes = make([]mux.Process, len(processes))
		for i, process := range processes {
			opts.Processes[i] = mux.Process{
				PID:  process.PID,
				Name: process.Name,
				Args: process.Args,
			}
		}
	}

	servers, err := discoverServers(ctx, opts)
	if err != nil {
		return nil, err
	}

	var (
		panes       []Pane
		queryErrors []error
	)

	seenPanes := make(map[string]struct{})

	for _, server := range servers {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list tmux panes: %w", err)
		}

		serverPanes, queryErr := query(ctx, server)
		if queryErr != nil {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("list tmux panes: %w", err)
			}

			if !errors.Is(queryErr, gotmux.ErrNoServer) {
				queryErrors = append(
					queryErrors,
					fmt.Errorf("tmux server %q: %w", server.Identity, queryErr),
				)
			}

			continue
		}

		panes = appendCanonicalPanes(panes, serverPanes, server.Identity, seenPanes)
	}

	return panes, errors.Join(queryErrors...)
}

func resolveCurrentSession(info gotmux.CurrentInfo) (string, string) {
	if session, ok := info.Session.Get(); ok {
		return string(session.ID), session.Name
	}

	id, _ := info.Pane.SessionID.Get()
	name, _ := info.Pane.SessionName.Get()

	return string(id), name
}

func resolveCurrentWindow(info gotmux.CurrentInfo) (string, string, string) {
	windowID := string(info.Pane.WindowID)
	if windowID == "" {
		windowID = string(info.Window.ID)
	}

	index := ""

	name := info.Window.Name
	if link, ok := info.Link.Get(); ok {
		index = strconv.Itoa(link.Index)
		if name == "" {
			name = link.WindowName
		}
	} else if windex, ok := info.Pane.WindowIndex.Get(); ok {
		index = strconv.Itoa(windex)
	}

	if wname, ok := info.Pane.WindowName.Get(); ok && name == "" {
		name = wname
	}

	return windowID, index, name
}

func locationFromCurrentInfo(info gotmux.CurrentInfo, fallbackSocket string) registry.Location {
	sessionID, sessionName := resolveCurrentSession(info)
	windowID, windowIndex, windowName := resolveCurrentWindow(info)

	clientTTY := ""
	if client, ok := info.Client.Get(); ok {
		clientTTY = client.TTY
	}

	serverSocket := info.Identity.ReportedSocket
	if serverSocket == "" {
		serverSocket = info.Identity.Endpoint.SocketPath
	}

	if serverSocket == "" {
		serverSocket = fallbackSocket
	}

	return registry.Location{
		WorkspaceID: "", WorkspaceName: "", TabID: "", TabIndex: "", TabName: "",
		Kind:            registry.MultiplexerTmux,
		ServerID:        serverSocket,
		SessionID:       sessionID,
		SessionName:     sessionName,
		WindowID:        windowID,
		WindowIndex:     windowIndex,
		WindowName:      windowName,
		PaneID:          string(info.Pane.ID),
		PaneIndex:       strconv.Itoa(info.Pane.Index),
		PaneCurrentPath: info.Pane.CurrentPath,
		PanePID:         info.Pane.PID,
		PaneTTY:         info.Pane.TTY,
		ClientTTY:       clientTTY,
	}
}

func paneFromGotmux(p gotmux.PaneInfo, fallbackIdentity string) Pane {
	sessionID := ""
	if sid, ok := p.SessionID.Get(); ok {
		sessionID = string(sid)
	}

	sessionName := ""
	if sname, ok := p.SessionName.Get(); ok {
		sessionName = sname
	}

	windowIndex := ""
	if windex, ok := p.WindowIndex.Get(); ok {
		windowIndex = strconv.Itoa(windex)
	}

	windowName := ""
	if wname, ok := p.WindowName.Get(); ok {
		windowName = wname
	}

	serverIdentity := p.Handle().ServerIdentity().ReportedSocket
	if serverIdentity == "" {
		serverIdentity = fallbackIdentity
	}

	return Pane{
		Location: registry.Location{
			WorkspaceID: "", WorkspaceName: "", TabID: "", TabIndex: "", TabName: "",
			Kind:            registry.MultiplexerTmux,
			ServerID:        serverIdentity,
			SessionID:       sessionID,
			SessionName:     sessionName,
			WindowID:        string(p.WindowID),
			WindowIndex:     windowIndex,
			WindowName:      windowName,
			PaneID:          string(p.ID),
			PaneIndex:       strconv.Itoa(p.Index),
			PaneCurrentPath: p.CurrentPath,
			PanePID:         p.PID,
			PaneTTY:         p.TTY,
			ClientTTY:       "",
		},
		PanePID: p.PID,
		PaneTTY: p.TTY,
		Program: programStatus(p),
	}
}

func programStatusFields() []string {
	return []string{programStateField, programAppField, programKindField}
}

func programStatus(p gotmux.PaneInfo) *mux.ProgramStatus {
	// tmux expands a variable it does not know to an empty string, so a server
	// without program status support reports no record.
	state, _ := p.Raw(programStateField)
	if len(state) == 0 {
		return nil
	}

	app, _ := p.Raw(programAppField)
	kind, _ := p.Raw(programKindField)

	return &mux.ProgramStatus{
		App:   string(app),
		State: mux.ProgramState(state),
		Kind:  string(kind),
	}
}

func queryServerPanesGotmux(ctx context.Context, server serverSpec) ([]Pane, error) {
	s := server.client
	if s == nil {
		cfg, err := gotmuxConfigForIdentity(server.Identity)
		if err != nil {
			return nil, err
		}

		s, err = gotmux.New(cfg)
		if err != nil {
			return nil, fmt.Errorf("init tmux server: %w", err)
		}
	}

	paneInfos, err := s.PanesWith(ctx, gotmux.QueryOptions{ExtraFields: programStatusFields()})
	if err != nil {
		return nil, fmt.Errorf("list panes: %w", err)
	}

	serverPanes := make([]Pane, 0, len(paneInfos))
	for _, p := range paneInfos {
		serverPanes = append(serverPanes, paneFromGotmux(p, server.Identity))
	}

	return serverPanes, nil
}

func appendCanonicalPanes(
	panes []Pane, serverPanes []Pane,
	fallbackIdentity string,
	seen map[string]struct{},
) []Pane {
	for _, pane := range serverPanes {
		if pane.Location.ServerID == "" {
			pane.Location.ServerID = fallbackIdentity
		}

		pane.PanePID = pane.Location.PanePID
		pane.PaneTTY = pane.Location.PaneTTY

		key := pane.Location.ServerID + "\x00" + pane.Location.PaneID
		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}

		panes = append(panes, pane)
	}

	return panes
}

func tmuxServerSocket(tmuxEnv string) string {
	vars, err := gotmux.ParseTmuxVars(gotmux.TmuxVars{TMUX: tmuxEnv, TMUXPane: ""})
	if err != nil {
		return ""
	}

	return vars.SocketPath
}

func locationFromEnv(env Env) registry.Location {
	if env.TMUX == "" && env.TMUXPane == "" {
		var tmux registry.Location

		return tmux
	}

	return registry.Location{
		WorkspaceID: "", WorkspaceName: "", TabID: "", TabIndex: "", TabName: "",
		Kind:            registry.MultiplexerTmux,
		ServerID:        tmuxServerSocket(env.TMUX),
		SessionID:       "",
		SessionName:     "",
		WindowID:        "",
		WindowIndex:     "",
		WindowName:      "",
		PaneID:          env.TMUXPane,
		PaneIndex:       "",
		PaneCurrentPath: "",
		PanePID:         0,
		PaneTTY:         "",
		ClientTTY:       "",
	}
}
