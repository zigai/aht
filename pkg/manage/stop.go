package manage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"syscall"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/mux/drivers"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	stopTargetMaxAge      = 30 * time.Minute
	stopMethodProcess     = "pid-interrupt"
	stopPollInterval      = 50 * time.Millisecond
	stopFallbackWait      = time.Second
	stopInterruptKeyToken = "C-c"
)

var (
	ErrStopFailed        = errors.New("one or more sessions failed to stop")
	ErrProcessDidNotExit = errors.New("process did not exit")
	errUnknownStopMethod = errors.New("unknown stop method")
	errNoPaneInterrupt   = errors.New("multiplexer cannot interrupt a pane")
)

//exhaustruct:optional
type StopOptions struct {
	DryRun bool
	// Policy overrides the harness adapter's default stop policy when non-nil.
	Policy       *StopPolicyOverride
	PollInterval time.Duration
	signaler     stopSignaler
}

//exhaustruct:optional
type StopPolicyOverride struct {
	ExitTimeout time.Duration
}

type StopResult struct {
	//exhaustruct:optional
	Stoppable int `json:"stoppable"`
	//exhaustruct:optional
	Stopped int `json:"stopped"`
	//exhaustruct:optional
	Skipped int `json:"skipped"`
	//exhaustruct:optional
	Failed  int                 `json:"failed"`
	DryRun  bool                `json:"dry_run,omitempty"`
	Results []StopSessionResult `json:"results,omitempty"`
}

type StopSessionResult struct {
	ID       string             `json:"id"`
	Harness  registry.Harness   `json:"harness"`
	Presence registry.Presence  `json:"presence"`
	Activity *registry.Activity `json:"activity"`
	//exhaustruct:optional
	Method string `json:"method,omitempty"`
	//exhaustruct:optional
	Target string `json:"target,omitempty"`
	Status string `json:"status"`
	//exhaustruct:optional
	Reason string `json:"reason,omitempty"`
	//exhaustruct:optional
	Error string `json:"error,omitempty"`
}

type stopSignaler interface {
	ValidateStopTarget(
		ctx context.Context,
		session registry.Session,
		target stopTarget,
	) (stopTargetValidation, error)
	SendMultiplexerKeys(
		ctx context.Context,
		kind registry.MultiplexerKind,
		serverIdentity string,
		paneID string,
		keys ...string,
	) error
	SendProcessSignal(pid int, sig os.Signal) error
	ProcessAlive(ctx context.Context, session registry.Session) (bool, error)
}

type defaultStopSignaler struct{}

type stopTargetValidation struct {
	OK bool
	//exhaustruct:optional
	Reason string
}

type stopTarget struct {
	Method string
	Target string
	//exhaustruct:optional
	Kind registry.MultiplexerKind
	//exhaustruct:optional
	ServerIdentity string
	//exhaustruct:optional
	PID int
}

// StopSessions gracefully stops every valid live session in sessions using each
// harness adapter's stop sequence and verifies process exit when tracked.
func StopSessions(
	ctx context.Context,
	sessions []registry.Session,
	opts StopOptions,
) (StopResult, error) {
	signaler := opts.signaler
	if signaler == nil {
		signaler = defaultStopSignaler{}
	}

	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = stopPollInterval
	}

	ordered := append([]registry.Session(nil), sessions...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	result := StopResult{
		DryRun:  opts.DryRun,
		Results: make([]StopSessionResult, 0, len(ordered)),
	}
	seen := make(map[string]bool, len(ordered))

	for _, session := range ordered {
		if ctx.Err() != nil {
			break
		}

		entry := stopOneSession(ctx, session, opts, signaler, pollInterval, seen, &result)
		result.Results = append(result.Results, entry)
	}

	return finalizeStopResult(ctx, result)
}

func finalizeStopResult(ctx context.Context, result StopResult) (StopResult, error) {
	if result.Failed > 0 {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(ErrStopFailed, fmt.Errorf("stop sessions: %w", err))
		}

		return result, ErrStopFailed
	}

	if err := ctx.Err(); err != nil {
		return result, fmt.Errorf("stop sessions: %w", err)
	}

	return result, nil
}

func stopOneSession(
	ctx context.Context,
	session registry.Session,
	opts StopOptions,
	signaler stopSignaler,
	pollInterval time.Duration,
	seen map[string]bool,
	summary *StopResult,
) StopSessionResult {
	entry := StopSessionResult{
		ID:       session.ID,
		Harness:  session.Harness,
		Presence: session.Presence(),
		Activity: session.Activity(),
		Status:   "skipped",
	}
	if session.Presence() != registry.PresenceLive {
		entry.Reason = "session is not live"
		summary.Skipped++

		return entry
	}

	target, ok := stopTargetForSession(session)
	if !ok {
		entry.Reason = "no stop target"
		summary.Skipped++

		return entry
	}

	entry.Method = target.Method
	entry.Target = target.Target

	validation, err := signaler.ValidateStopTarget(ctx, session, target)
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry
	}

	if !validation.OK {
		entry.Reason = validation.Reason
		summary.Skipped++

		return entry
	}

	key := target.Method + "\x00" + target.ServerIdentity + "\x00" + target.Target
	if seen[key] {
		entry.Reason = "duplicate target"
		summary.Skipped++

		return entry
	}

	seen[key] = true
	summary.Stoppable++

	if opts.DryRun {
		entry.Status = "would_stop"

		return entry
	}

	policy := adapters.StopPolicyFor(session.Harness)
	if opts.Policy != nil && opts.Policy.ExitTimeout > 0 {
		policy.ExitTimeout = opts.Policy.ExitTimeout
	}

	if err := executeStop(ctx, signaler, session, target, policy, pollInterval); err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry
	}

	entry.Status = "stopped"
	summary.Stopped++

	return entry
}

func executeStop(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	target stopTarget,
	policy harness.StopPolicy,
	pollInterval time.Duration,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	trackable := session.Process != nil && session.Process.Complete()

	if target.Method == stopMethodProcess {
		if err := signaler.SendProcessSignal(target.PID, os.Interrupt); err != nil {
			return fmt.Errorf("send process interrupt: %w", err)
		}

		return verifyStopExit(ctx, signaler, session, policy, pollInterval, trackable)
	}

	for index, step := range policy.Steps {
		exited, err := runMultiplexerStopStep(
			ctx,
			signaler,
			session,
			target,
			step,
			index > 0,
			pollInterval,
			trackable,
		)
		if err != nil {
			return err
		}

		if exited {
			return nil
		}
	}

	return verifyStopExit(ctx, signaler, session, policy, pollInterval, trackable)
}

func runMultiplexerStopStep(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	target stopTarget,
	step harness.StopStep,
	waitBeforeStep bool,
	pollInterval time.Duration,
	trackable bool,
) (bool, error) {
	if waitBeforeStep && step.Delay > 0 {
		exited, err := waitForProcessExit(
			ctx,
			signaler,
			session,
			step.Delay,
			pollInterval,
			trackable,
		)
		if err != nil || exited {
			return exited, err
		}
	}

	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("send stop signal: %w", err)
	}

	keys := step.Keys
	if len(keys) == 0 {
		keys = []string{stopInterruptKeyToken}
	}

	if err := signaler.SendMultiplexerKeys(
		ctx,
		target.Kind,
		target.ServerIdentity,
		target.Target,
		keys...,
	); err != nil {
		return false, fmt.Errorf("send %s stop keys: %w", target.Kind, err)
	}

	return false, nil
}

func verifyStopExit(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	policy harness.StopPolicy,
	pollInterval time.Duration,
	trackable bool,
) error {
	if !trackable {
		return nil
	}

	exited, err := waitForProcessExit(
		ctx,
		signaler,
		session,
		policy.ExitTimeout,
		pollInterval,
		true,
	)
	if err != nil {
		return err
	}

	if exited {
		return nil
	}

	if !policy.SignalFallback || sharedHarnessProcess(session.Harness) {
		return ErrProcessDidNotExit
	}

	return signalFallbackStop(ctx, signaler, session, policy.ExitTimeout, pollInterval)
}

func signalFallbackStop(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	exitTimeout time.Duration,
	pollInterval time.Duration,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	alive, err := signaler.ProcessAlive(ctx, session)
	if err != nil {
		return err
	}

	if !alive {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	if err := signaler.SendProcessSignal(session.Process.PID, syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}

		return fmt.Errorf("send process terminate fallback: %w", err)
	}

	wait := min(exitTimeout, stopFallbackWait)

	exited, err := waitForProcessExit(ctx, signaler, session, wait, pollInterval, true)
	if err != nil {
		return err
	}

	if exited {
		return nil
	}

	return ErrProcessDidNotExit
}

func waitForProcessExit(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	timeout time.Duration,
	pollInterval time.Duration,
	trackable bool,
) (bool, error) {
	if !trackable {
		return false, sleepBetweenStopSteps(ctx, timeout)
	}

	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("wait for process exit: %w", err)
	}

	alive, err := signaler.ProcessAlive(ctx, session)
	if err != nil {
		return false, err
	}

	if !alive {
		return true, nil
	}

	if timeout <= 0 {
		return false, nil
	}

	return pollProcessExit(ctx, signaler, session, timeout, pollInterval)
}

func sleepBetweenStopSteps(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("wait between stop steps: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func pollProcessExit(
	ctx context.Context,
	signaler stopSignaler,
	session registry.Session,
	timeout time.Duration,
	pollInterval time.Duration,
) (bool, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("wait for process exit: %w", ctx.Err())
		case <-deadline.C:
			alive, err := signaler.ProcessAlive(ctx, session)
			if err != nil {
				return false, err
			}

			return !alive, nil
		case <-ticker.C:
			alive, err := signaler.ProcessAlive(ctx, session)
			if err != nil {
				return false, err
			}

			if !alive {
				return true, nil
			}
		}
	}
}

func (defaultStopSignaler) ValidateStopTarget(
	ctx context.Context,
	session registry.Session,
	target stopTarget,
) (stopTargetValidation, error) {
	latest := time.Time{}
	if session.Observations.Process != nil {
		latest = session.Observations.Process.ObservedAt
	}

	if session.Observations.Location != nil &&
		session.Observations.Location.ObservedAt.After(latest) {
		latest = session.Observations.Location.ObservedAt
	}

	if latest.IsZero() || time.Since(latest) > stopTargetMaxAge {
		return stopTargetValidation{OK: false, Reason: "observation too old"}, nil
	}

	if target.Method == stopMethodProcess {
		if session.Process == nil || !session.Process.Complete() {
			return stopTargetValidation{OK: false, Reason: "missing process start identity"}, nil
		}

		return revalidateProcess(ctx, session)
	}

	driver, _ := drivers.Find(target.Kind)

	_, canSendKeys := driver.(mux.KeySender)
	_, canInterrupt := driver.(mux.Interrupter)

	if (!canSendKeys && !canInterrupt) || paneStopMethod(target.Kind) != target.Method {
		return stopTargetValidation{}, fmt.Errorf("%w: %q", errUnknownStopMethod, target.Method)
	}

	return validatePaneStopTarget(ctx, session, driver)
}

func (defaultStopSignaler) SendMultiplexerKeys(
	ctx context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
	keys ...string,
) error {
	driver, _ := drivers.Find(kind)

	if sender, ok := driver.(mux.KeySender); ok {
		if err := sender.SendKeys(ctx, serverIdentity, paneID, keys...); err != nil {
			return fmt.Errorf("send multiplexer keys: %w", err)
		}

		return nil
	}

	interrupter, ok := driver.(mux.Interrupter)
	if !ok {
		return fmt.Errorf("%w: %q", errNoPaneInterrupt, kind)
	}

	if err := interrupter.SendInterrupt(ctx, serverIdentity, paneID); err != nil {
		return fmt.Errorf("send multiplexer interrupt: %w", err)
	}

	return nil
}

func (defaultStopSignaler) SendProcessSignal(pid int, sig os.Signal) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}

	if err := proc.Signal(sig); err != nil {
		return fmt.Errorf("signal process %d: %w", pid, err)
	}

	return nil
}

func (defaultStopSignaler) ProcessAlive(
	ctx context.Context,
	session registry.Session,
) (bool, error) {
	if session.Process == nil || !session.Process.Complete() {
		return false, nil
	}

	proc, found, err := processinfo.Lookup(ctx, session.Process.PID)
	if err != nil {
		return false, fmt.Errorf("lookup process %d: %w", session.Process.PID, err)
	}

	if !found || proc.StartIdentity == "" || proc.StartIdentity != session.Process.StartIdentity {
		return false, nil
	}

	return true, nil
}

func validatePaneStopTarget(
	ctx context.Context,
	session registry.Session,
	driver mux.Driver,
) (stopTargetValidation, error) {
	panes, err := driver.ListPanes(ctx, nil)
	if err != nil {
		return stopTargetValidation{}, fmt.Errorf("list %s panes: %w", driver.Kind(), err)
	}

	validation := paneStopTargetValidation(session, panes)
	if !validation.OK {
		return validation, nil
	}

	return revalidatePaneForegroundProcess(ctx, session)
}

func revalidatePaneForegroundProcess(
	ctx context.Context,
	session registry.Session,
) (stopTargetValidation, error) {
	if session.Process == nil || session.Process.PID <= 0 {
		return stopTargetValidation{OK: true}, nil
	}

	if !session.Process.Complete() {
		return stopTargetValidation{OK: false, Reason: "missing process start identity"}, nil
	}

	proc, found, err := processinfo.Lookup(ctx, session.Process.PID)
	if err != nil {
		return stopTargetValidation{}, fmt.Errorf("find process: %w", err)
	}

	if validation := stopProcessValidation(session, proc, found); !validation.OK {
		return validation, nil
	}

	if runtime.GOOS != "windows" && !proc.Foreground {
		return stopTargetValidation{OK: false, Reason: "process is not in foreground"}, nil
	}

	return stopTargetValidation{OK: true}, nil
}

func paneStopTargetValidation(session registry.Session, panes []mux.Pane) stopTargetValidation {
	if runtime.GOOS != "windows" && session.Process != nil && !session.Process.Foreground {
		return stopTargetValidation{OK: false, Reason: "tracked process is not in foreground"}
	}

	paneIDFound := false

	for _, pane := range panes {
		if pane.Location.PaneID != session.Location.PaneID {
			continue
		}

		paneIDFound = true

		if paneTargetMatchesSession(session.Location, pane.Location) {
			return stopTargetValidation{OK: true}
		}
	}

	if paneIDFound {
		return stopTargetValidation{OK: false, Reason: "multiplexer pane identity changed"}
	}

	return stopTargetValidation{OK: false, Reason: "multiplexer pane no longer exists"}
}

func revalidateProcess(
	ctx context.Context,
	session registry.Session,
) (stopTargetValidation, error) {
	proc, found, err := processinfo.Lookup(ctx, session.Process.PID)
	if err != nil {
		return stopTargetValidation{}, fmt.Errorf("find process: %w", err)
	}

	return stopProcessValidation(session, proc, found), nil
}

func stopProcessValidation(
	session registry.Session,
	proc processinfo.Process,
	found bool,
) stopTargetValidation {
	if !found || proc.StartIdentity == "" {
		return stopTargetValidation{OK: false, Reason: "process no longer exists"}
	}

	if proc.StartIdentity != session.Process.StartIdentity {
		return stopTargetValidation{OK: false, Reason: "process identity changed"}
	}

	if id, ok := adapters.ResolveProcess(proc); !ok || id != session.Harness {
		return stopTargetValidation{OK: false, Reason: "process command changed"}
	}

	return stopTargetValidation{OK: true}
}

func paneTargetMatchesSession(a registry.Location, b registry.Location) bool {
	if a.ServerID == "" || b.ServerID == "" || !registry.PathsEqual(a.ServerID, b.ServerID) {
		return false
	}

	if a.PanePID > 0 && b.PanePID > 0 && a.PanePID != b.PanePID {
		return false
	}

	for _, pair := range [][2]string{
		{a.SessionID, b.SessionID},
		{a.SessionName, b.SessionName},
		{a.WindowID, b.WindowID},
		{a.WindowIndex, b.WindowIndex},
		{a.PaneIndex, b.PaneIndex},
	} {
		if pair[0] != "" && pair[1] != "" && pair[0] != pair[1] {
			return false
		}
	}

	return true
}

func paneStopMethod(kind registry.MultiplexerKind) string {
	return string(kind) + "-interrupt"
}

func stopTargetForSession(session registry.Session) (stopTarget, bool) {
	driver, _ := drivers.Find(session.Location.Kind)
	_, canSendKeys := driver.(mux.KeySender)
	_, canInterrupt := driver.(mux.Interrupter)

	if (canSendKeys || canInterrupt) &&
		session.Location.PaneID != "" && session.Location.ServerID != "" {
		return stopTarget{
			Method:         paneStopMethod(session.Location.Kind),
			Target:         session.Location.PaneID,
			Kind:           session.Location.Kind,
			ServerIdentity: session.Location.ServerID,
		}, true
	}

	if session.Process != nil && session.Process.PID > 0 && !sharedHarnessProcess(session.Harness) {
		return stopTarget{
			Method: stopMethodProcess,
			Target: strconv.Itoa(session.Process.PID),
			PID:    session.Process.PID,
		}, true
	}

	return stopTarget{}, false
}

func sharedHarnessProcess(id registry.Harness) bool {
	rules := adapters.Rules{}

	return rules.Known(id) && !rules.Policy(id).ExclusiveProcess
}
