package herdr

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/zigai/aht/v2/internal/command"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	envEnabled     = "HERDR_ENV"
	envSessionName = "HERDR_SESSION"
	envSocketPath  = "HERDR_SOCKET_PATH"
	envWorkspaceID = "HERDR_WORKSPACE_ID"
	envTabID       = "HERDR_TAB_ID"
	envPaneID      = "HERDR_PANE_ID"
)

var (
	errMissingSnapshot       = errors.New("herdr response has no snapshot")
	errMissingProcessInfo    = errors.New("herdr response has no process info")
	errPaneRequired          = errors.New("herdr pane is required")
	errInvalidSessionsOutput = errors.New("invalid herdr sessions output")
)

type CommandRunner func(context.Context, map[string]string, ...string) (string, error)

type ListOptions struct {
	Run      CommandRunner
	LookPath func(string) (string, error)
}

type CaptureOptions struct {
	Run CommandRunner
}

type namedItem struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	Name        string `json:"name"`
	Label       string `json:"label"`
	Title       string `json:"title"`
}

type paneItem struct {
	PaneID        string `json:"pane_id"`
	ID            string `json:"id"`
	WorkspaceID   string `json:"workspace_id"`
	TabID         string `json:"tab_id"`
	ForegroundCWD string `json:"foreground_cwd"`
	CWD           string `json:"cwd"`
	TerminalTitle string `json:"terminal_title_stripped"`
	Title         string `json:"title"`
	Label         string `json:"label"`
	AgentStatus   string `json:"agent_status"`
	Status        string `json:"status"`
	AgentName     string `json:"agent_name"`
	Agent         string `json:"agent"`
	Exited        bool   `json:"exited"`
	Closed        bool   `json:"closed"`
}

type agentItem struct {
	PaneID      string `json:"pane_id"`
	Agent       string `json:"agent"`
	Name        string `json:"name"`
	Label       string `json:"label"`
	AgentStatus string `json:"agent_status"`
	Status      string `json:"status"`
	State       string `json:"state"`
}

type snapshot struct {
	Workspaces []namedItem `json:"workspaces"`
	Tabs       []namedItem `json:"tabs"`
	Panes      []paneItem  `json:"panes"`
	Agents     []agentItem `json:"agents"`
}

type processItem struct {
	PID     int      `json:"pid"`
	Cmdline string   `json:"cmdline"`
	Command string   `json:"command"`
	Name    string   `json:"name"`
	Argv    []string `json:"argv"`
	Args    []string `json:"args"`
	CWD     string   `json:"cwd"`
}

type processInfo struct {
	ShellPID            int           `json:"shell_pid"`
	ProcessGroupID      int           `json:"foreground_process_group_id"`
	ForegroundPGID      int           `json:"foreground_pgid"`
	ForegroundProcesses []processItem `json:"foreground_processes"`
}

type sessionItem struct {
	Name        string `json:"name"`
	SessionName string `json:"session_name"`
	ID          string `json:"id"`
	SocketPath  string `json:"socket_path"`
	Running     *bool  `json:"running"`
	Exited      bool   `json:"exited"`
	Dead        bool   `json:"dead"`
}

func ListPanes(ctx context.Context) ([]mux.Pane, error) {
	return ListPanesWithOptions(ctx, ListOptions{Run: nil, LookPath: nil})
}

func ListPanesWithOptions(ctx context.Context, opts ListOptions) ([]mux.Pane, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list herdr panes: %w", err)
	}

	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	if opts.Run == nil {
		if _, err := lookPath("herdr"); err != nil {
			//nolint:nilerr // an optional unavailable multiplexer contributes no panes
			return nil, nil
		}

		opts.Run = runHerdr
	}

	sessionOutput, err := opts.Run(ctx, nil, "session", "list", "--json")
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("list herdr sessions: %w", ctxErr)
	}

	if err != nil {
		if outputUnavailable(sessionOutput) {
			return nil, nil
		}

		return nil, fmt.Errorf("list herdr sessions: %w", err)
	}

	sessions, err := parseSessions(sessionOutput)
	if err != nil {
		return nil, err
	}

	panes := make([]mux.Pane, 0)

	var listErrors []error

	for _, session := range sessions {
		sessionPanes, sessionErr := listSessionPanes(ctx, opts.Run, session)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list herdr panes: %w", err)
		}

		if sessionErr != nil {
			listErrors = append(listErrors, sessionErr)
		}

		panes = append(panes, sessionPanes...)
	}

	return panes, errors.Join(listErrors...)
}

func CapturePane(ctx context.Context, pane mux.Pane) (mux.ScreenSnapshot, error) {
	return CapturePaneWithOptions(ctx, pane, CaptureOptions{Run: nil})
}

func CapturePaneWithOptions(
	ctx context.Context,
	pane mux.Pane,
	opts CaptureOptions,
) (mux.ScreenSnapshot, error) {
	if pane.Location.Kind != registry.MultiplexerHerdr || pane.Location.PaneID == "" {
		return mux.ScreenSnapshot{}, errPaneRequired
	}

	run := opts.Run
	if run == nil {
		run = runHerdr
	}

	env := make(map[string]string)
	if pane.Location.SessionName != "" {
		env[envSessionName] = pane.Location.SessionName
	}

	if pane.Location.ServerID != "" {
		env[envSocketPath] = pane.Location.ServerID
	}

	output, err := run(ctx, env, "pane", "read", pane.Location.PaneID, "--source", "detection")
	if err != nil {
		return mux.ScreenSnapshot{}, fmt.Errorf("capture herdr pane: %w", err)
	}

	return mux.ScreenSnapshot{Text: output, Title: pane.Title}, nil
}

func (n namedItem) displayName() string {
	return cmp.Or(n.Label, n.Name, n.Title)
}

func (n namedItem) workspaceKey() string {
	return cmp.Or(n.WorkspaceID, n.ID)
}

func (n namedItem) tabKey() string {
	return cmp.Or(n.TabID, n.ID)
}

func listSessionPanes(
	ctx context.Context,
	run CommandRunner,
	session sessionItem,
) ([]mux.Pane, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read herdr snapshot: %w", err)
	}

	name := session.liveName()
	env := map[string]string{envSessionName: name, envSocketPath: session.SocketPath}

	output, err := run(ctx, env, "api", "snapshot")
	if err != nil {
		return nil, fmt.Errorf("read herdr session %q snapshot: %w", name, err)
	}

	panes, err := parseSnapshot(session, output)
	if err != nil {
		return nil, fmt.Errorf("herdr session %q: %w", name, err)
	}

	var listErrors []error

	for index := range panes {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read herdr pane process info: %w", err)
		}

		processOutput, processErr := run(
			ctx,
			env,
			"pane",
			"process-info",
			"--pane",
			panes[index].Location.PaneID,
		)
		if processErr != nil {
			listErrors = append(
				listErrors,
				fmt.Errorf("read herdr pane process info: %w", processErr),
			)

			continue
		}

		if err := applyPaneProcessInfo(&panes[index], processOutput); err != nil {
			listErrors = append(
				listErrors,
				fmt.Errorf("herdr pane %q: %w", panes[index].Location.PaneID, err),
			)
		}
	}

	return panes, errors.Join(listErrors...)
}

func applyPaneProcessInfo(pane *mux.Pane, output string) error {
	refs, processGroupID, err := parseProcessInfo(output)
	if err != nil {
		return err
	}

	pane.Processes = refs
	if pane.Location.PanePID == 0 && len(refs) > 0 {
		pane.Location.PanePID = refs[0].PID
	}

	for index := range pane.Processes {
		if pane.Processes[index].ProcessGroupID == 0 {
			pane.Processes[index].ProcessGroupID = processGroupID
		}
	}

	return nil
}

func parseSessions(output string) ([]sessionItem, error) {
	if sessions, ok := parseContainerSessions(output); ok {
		return sessions, nil
	}

	if sessions, ok := parseSessionArray(output); ok {
		return sessions, nil
	}

	return nil, errInvalidSessionsOutput
}

func parseContainerSessions(output string) ([]sessionItem, bool) {
	var container struct {
		Result *struct {
			Sessions []sessionItem `json:"sessions"`
		} `json:"result"`
		Sessions []sessionItem `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(output), &container); err != nil {
		return nil, false
	}

	if container.Sessions == nil && container.Result == nil {
		return nil, false
	}

	list := container.Sessions
	if container.Result != nil {
		list = container.Result.Sessions
	}

	sessions := make([]sessionItem, 0, len(list))
	for _, s := range list {
		if s.liveName() != "" {
			sessions = append(sessions, s)
		}
	}

	return sessions, true
}

func parseSessionArray(output string) ([]sessionItem, bool) {
	var rawSessions []json.RawMessage
	if err := json.Unmarshal([]byte(output), &rawSessions); err != nil {
		return nil, false
	}

	var sessions []sessionItem

	for _, item := range rawSessions {
		var session sessionItem

		var name string
		if err := json.Unmarshal(item, &name); err == nil {
			session.Name = strings.TrimSpace(name)
		} else if err := json.Unmarshal(item, &session); err != nil {
			continue
		}

		if session.liveName() != "" {
			sessions = append(sessions, session)
		}
	}

	return sessions, true
}

func snapshotNames(items []namedItem, key func(namedItem) string) map[string]string {
	names := make(map[string]string, len(items))
	for _, item := range items {
		if id := key(item); id != "" {
			names[id] = item.displayName()
		}
	}

	return names
}

func parseSnapshot(session sessionItem, output string) ([]mux.Pane, error) {
	var resp struct {
		Result struct {
			Snapshot *snapshot `json:"snapshot"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		return nil, fmt.Errorf("parse herdr snapshot: %w", err)
	}

	data := resp.Result.Snapshot
	if data == nil {
		return nil, errMissingSnapshot
	}

	agentsByPane := make(map[string]agentItem, len(data.Agents))
	for _, agent := range data.Agents {
		if agent.PaneID != "" {
			agentsByPane[agent.PaneID] = agent
		}
	}

	workspaceNames := snapshotNames(data.Workspaces, namedItem.workspaceKey)
	tabNames := snapshotNames(data.Tabs, namedItem.tabKey)

	panes := make([]mux.Pane, 0, len(data.Panes))
	for _, item := range data.Panes {
		if item.Exited || item.Closed {
			continue
		}

		paneID := cmp.Or(item.PaneID, item.ID)
		if paneID == "" {
			continue
		}

		agent := agentsByPane[paneID]
		status := cmp.Or(
			item.AgentStatus,
			item.Status,
			agent.AgentStatus,
			agent.Status,
			agent.State,
		)
		activity := activityFromStatus(status)
		cwd := cmp.Or(item.ForegroundCWD, item.CWD)
		agentName := cmp.Or(agent.Agent, agent.Name, agent.Label, item.Agent, item.AgentName)
		title := cmp.Or(item.TerminalTitle, item.Title, item.Label, agentName)

		location := registry.Location{
			ServerID:        session.SocketPath,
			SessionID:       "",
			TabIndex:        "",
			WindowID:        "",
			WindowIndex:     "",
			WindowName:      "",
			PaneIndex:       "",
			PanePID:         0,
			PaneTTY:         "",
			ClientTTY:       "",
			Kind:            registry.MultiplexerHerdr,
			SessionName:     session.liveName(),
			WorkspaceID:     item.WorkspaceID,
			WorkspaceName:   workspaceNames[item.WorkspaceID],
			TabID:           item.TabID,
			TabName:         tabNames[item.TabID],
			PaneID:          paneID,
			PaneCurrentPath: cwd,
		}
		panes = append(panes, mux.Pane{
			Location:    location,
			CWD:         cwd,
			Command:     agentName,
			Title:       title,
			Activity:    activity,
			StateReason: "herdr_agent_status",
		})
	}

	return panes, nil
}

func parseProcessInfo(output string) ([]mux.ProcessRef, int, error) {
	var resp struct {
		Result struct {
			ProcessInfo *processInfo `json:"process_info"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		return nil, 0, fmt.Errorf("parse herdr process info: %w", err)
	}

	data := resp.Result.ProcessInfo
	if data == nil {
		return nil, 0, errMissingProcessInfo
	}

	processGroupID := cmp.Or(data.ProcessGroupID, data.ForegroundPGID)

	refs := make([]mux.ProcessRef, 0, len(data.ForegroundProcesses)+1)
	for _, item := range data.ForegroundProcesses {
		if item.PID <= 0 {
			continue
		}

		commandLine := cmp.Or(item.Cmdline, item.Command, item.Name)
		if commandLine == "" {
			argv := item.Argv
			if len(argv) == 0 {
				argv = item.Args
			}

			if len(argv) > 0 {
				commandLine = strings.Join(argv, " ")
			}
		}

		refs = append(refs, mux.ProcessRef{
			PID:            item.PID,
			ProcessGroupID: processGroupID,
			Command:        commandLine,
			CWD:            item.CWD,
		})
	}

	if data.ShellPID > 0 {
		refs = append(
			refs,
			mux.ProcessRef{PID: data.ShellPID, ProcessGroupID: 0, Command: "", CWD: ""},
		)
	}

	return refs, processGroupID, nil
}

func activityFromStatus(status string) *registry.Activity {
	var activity registry.Activity

	switch strings.ToLower(strings.TrimSpace(status)) {
	case "working", "running":
		activity = registry.ActivityRunning
	case "blocked", "waiting":
		activity = registry.ActivityWaiting
	case "idle", "done":
		activity = registry.ActivityIdle
	case "unknown", "":
		return nil
	default:
		return nil
	}

	return &activity
}

func outputUnavailable(output string) bool {
	value := strings.ToLower(output)

	return strings.Contains(value, "not running") || strings.Contains(value, "no session") ||
		strings.Contains(value, "connection refused")
}

func runHerdr(ctx context.Context, env map[string]string, args ...string) (string, error) {
	commandEnv := make([]string, 0, len(os.Environ())+len(env))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, overridden := env[key]; !overridden {
			commandEnv = append(commandEnv, entry)
		}
	}

	for key, value := range env {
		if value != "" {
			commandEnv = append(commandEnv, key+"="+value)
		}
	}

	output, err := command.Run(ctx, "herdr", commandEnv, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return string(output), fmt.Errorf("run herdr command: %w", ctxErr)
		}

		return string(output), fmt.Errorf("run herdr command: %w", err)
	}

	return string(output), nil
}

func locationFromEnv(env func(string) string) registry.Location {
	paneID, socketPath := env(envPaneID), env(envSocketPath)
	if strings.TrimSpace(paneID) == "" ||
		(env(envEnabled) != "1" && strings.TrimSpace(socketPath) == "") {
		var empty registry.Location
		return empty
	}

	return registry.Location{
		SessionID:       "",
		WorkspaceName:   "",
		TabIndex:        "",
		TabName:         "",
		WindowID:        "",
		WindowIndex:     "",
		WindowName:      "",
		PaneIndex:       "",
		PaneCurrentPath: "",
		PanePID:         0,
		PaneTTY:         "",
		ClientTTY:       "",
		Kind:            registry.MultiplexerHerdr,
		ServerID:        socketPath,
		SessionName:     env(envSessionName),
		WorkspaceID:     env(envWorkspaceID),
		TabID:           env(envTabID),
		PaneID:          strings.TrimSpace(paneID),
	}
}

func (s sessionItem) liveName() string {
	if s.Exited || s.Dead || s.Running != nil && !*s.Running {
		return ""
	}

	return cmp.Or(s.Name, s.SessionName, s.ID)
}
