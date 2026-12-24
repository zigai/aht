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
	targetMaxAge          = 30 * time.Minute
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
	ValidateTarget(
		ctx context.Context,
		session registry.Session,
		target sessionTarget,
	) (targetValidation, error)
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

type targetValidation struct {
	Valid bool
	//exhaustruct:optional
	Reason string
}

type sessionTarget struct {
	Method string
	ID     string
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
	stopper := sessionStopper{
		signaler:     signaler,
		pollInterval: pollInterval,
		dryRun:       opts.DryRun,
		policy:       opts.Policy,
		seen:         make(map[string]bool, len(ordered)),
		summary:      result,
	}

	for _, session := range ordered {
		if ctx.Err() != nil {
			break
		}

		entry := stopper.stopOne(ctx, session)
		stopper.summary.Results = append(stopper.summary.Results, entry)
	}

	return finalizeStopResult(ctx, stopper.summary)
}

type sessionStopper struct {
	signaler     stopSignaler
	pollInterval time.Duration
	dryRun       bool
	policy       *StopPolicyOverride
	seen         map[string]bool
	summary      StopResult
}

type stopAttempt struct {
	signaler     stopSignaler
	pollInterval time.Duration
	session      registry.Session
	target       sessionTarget
	policy       harness.StopPolicy
	trackable    bool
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

func (s *sessionStopper) stopOne(
	ctx context.Context,
	session registry.Session,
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
		s.summary.Skipped++

		return entry
	}

	target, ok := stopTargetForSession(session)
	if !ok {
		entry.Reason = "no stop target"
		s.summary.Skipped++

		return entry
	}

	entry.Method = target.Method
	entry.Target = target.ID

	validation, err := s.signaler.ValidateTarget(ctx, session, target)
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		s.summary.Failed++

		return entry
	}

	if !validation.Valid {
		entry.Reason = validation.Reason
		s.summary.Skipped++

		return entry
	}

	key := target.Method + "\x00" + target.ServerIdentity + "\x00" + target.ID
	if s.seen[key] {
		entry.Reason = "duplicate target"
		s.summary.Skipped++

		return entry
	}

	s.seen[key] = true
	s.summary.Stoppable++

	if s.dryRun {
		entry.Status = "would_stop"

		return entry
	}

	policy := adapters.StopPolicyFor(session.Harness)
	if s.policy != nil && s.policy.ExitTimeout > 0 {
		policy.ExitTimeout = s.policy.ExitTimeout
	}

	attempt := stopAttempt{
		signaler:     s.signaler,
		pollInterval: s.pollInterval,
		session:      session,
		target:       target,
		policy:       policy,
		trackable:    session.Process != nil && session.Process.Complete(),
	}
	if err := attempt.run(ctx); err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		s.summary.Failed++

		return entry
	}

	entry.Status = "stopped"
	s.summary.Stopped++

	return entry
}

func (a stopAttempt) run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	if a.target.Method == stopMethodProcess {
		if err := a.signaler.SendProcessSignal(a.target.PID, os.Interrupt); err != nil {
			if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
				return nil
			}

			return fmt.Errorf("send process interrupt: %w", err)
		}

		return a.verifyExit(ctx)
	}

	for index, step := range a.policy.Steps {
		exited, err := a.runMultiplexerStep(ctx, step, index > 0)
		if err != nil {
			return err
		}

		if exited {
			return nil
		}
	}

	return a.verifyExit(ctx)
}

func (a stopAttempt) runMultiplexerStep(
	ctx context.Context,
	step harness.StopStep,
	waitBeforeStep bool,
) (bool, error) {
	if waitBeforeStep {
		exited, err := a.waitForExit(ctx, step.Delay)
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

	if err := a.signaler.SendMultiplexerKeys(
		ctx,
		a.target.Kind,
		a.target.ServerIdentity,
		a.target.ID,
		keys...,
	); err != nil {
		return false, fmt.Errorf("send %s stop keys: %w", a.target.Kind, err)
	}

	return false, nil
}

func (a stopAttempt) verifyExit(ctx context.Context) error {
	if !a.trackable {
		return nil
	}

	exited, err := a.waitForExit(ctx, a.policy.ExitTimeout)
	if err != nil {
		return err
	}

	if exited {
		return nil
	}

	if !a.policy.SignalFallback || sharedHarnessProcess(a.session.Harness) {
		return ErrProcessDidNotExit
	}

	return a.signalFallback(ctx)
}

func (a stopAttempt) signalFallback(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	alive, err := a.signaler.ProcessAlive(ctx, a.session)
	if err != nil {
		return err
	}

	if !alive {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send stop signal: %w", err)
	}

	if err := a.signaler.SendProcessSignal(a.session.Process.PID, syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}

		return fmt.Errorf("send process terminate fallback: %w", err)
	}

	wait := min(a.policy.ExitTimeout, stopFallbackWait)

	exited, err := a.waitForExit(ctx, wait)
	if err != nil {
		return err
	}

	if exited {
		return nil
	}

	return ErrProcessDidNotExit
}

func (a stopAttempt) waitForExit(ctx context.Context, timeout time.Duration) (bool, error) {
	if !a.trackable {
		return false, sleepBetweenStopSteps(ctx, timeout)
	}

	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("wait for process exit: %w", err)
	}

	alive, err := a.signaler.ProcessAlive(ctx, a.session)
	if err != nil {
		return false, err
	}

	if !alive {
		return true, nil
	}

	if timeout <= 0 {
		return false, nil
	}

	return a.pollExit(ctx, timeout)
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

func (a stopAttempt) pollExit(ctx context.Context, timeout time.Duration) (bool, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	ticker := time.NewTicker(a.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("wait for process exit: %w", ctx.Err())
		case <-deadline.C:
			alive, err := a.signaler.ProcessAlive(ctx, a.session)
			if err != nil {
				return false, err
			}

			return !alive, nil
		case <-ticker.C:
			alive, err := a.signaler.ProcessAlive(ctx, a.session)
			if err != nil {
				return false, err
			}

			if !alive {
				return true, nil
			}
		}
	}
}

func (defaultStopSignaler) ValidateTarget(
	ctx context.Context,
	session registry.Session,
	target sessionTarget,
) (targetValidation, error) {
	latest := time.Time{}
	if session.Observations.Process != nil {
		latest = session.Observations.Process.ObservedAt
	}

	if session.Observations.Location != nil &&
		session.Observations.Location.ObservedAt.After(latest) {
		latest = session.Observations.Location.ObservedAt
	}

	if latest.IsZero() || time.Since(latest) > targetMaxAge {
		return targetValidation{Valid: false, Reason: "observation too old"}, nil
	}

	if target.Method == stopMethodProcess {
		if session.Process == nil || !session.Process.Complete() {
			return targetValidation{Valid: false, Reason: "missing process start identity"}, nil
		}

		return revalidateProcess(ctx, session)
	}

	driver, _ := drivers.Find(target.Kind)

	_, canSendKeys := driver.(mux.KeySender)
	_, canInterrupt := driver.(mux.Interrupter)

	if (!canSendKeys && !canInterrupt) || paneInterruptMethod(target.Kind) != target.Method {
		return targetValidation{}, fmt.Errorf("%w: %q", errUnknownStopMethod, target.Method)
	}

	return validatePaneTarget(ctx, session, driver)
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

func validatePaneTarget(
	ctx context.Context,
	session registry.Session,
	driver mux.Driver,
) (targetValidation, error) {
	panes, err := driver.ListPanes(ctx, nil)
	if err != nil {
		return targetValidation{}, fmt.Errorf("list %s panes: %w", driver.Kind(), err)
	}

	validation := paneStopTargetValidation(session, panes)
	if !validation.Valid {
		return validation, nil
	}

	return revalidatePaneForegroundProcess(ctx, session)
}

func revalidatePaneForegroundProcess(
	ctx context.Context,
	session registry.Session,
) (targetValidation, error) {
	if session.Process == nil || session.Process.PID <= 0 {
		return targetValidation{Valid: true}, nil
	}

	if !session.Process.Complete() {
		return targetValidation{Valid: false, Reason: "missing process start identity"}, nil
	}

	proc, found, err := processinfo.Lookup(ctx, session.Process.PID)
	if err != nil {
		return targetValidation{}, fmt.Errorf("find process: %w", err)
	}

	if validation := stopProcessValidation(session, proc, found); !validation.Valid {
		return validation, nil
	}

	if runtime.GOOS != "windows" && !proc.Foreground {
		return targetValidation{Valid: false, Reason: "process is not in foreground"}, nil
	}

	return targetValidation{Valid: true}, nil
}

func paneStopTargetValidation(session registry.Session, panes []mux.Pane) targetValidation {
	if runtime.GOOS != "windows" && session.Process != nil && !session.Process.Foreground {
		return targetValidation{Valid: false, Reason: "tracked process is not in foreground"}
	}

	paneIDFound := false

	for _, pane := range panes {
		if pane.Location.PaneID != session.Location.PaneID {
			continue
		}

		paneIDFound = true

		if paneTargetMatchesSession(session.Location, pane.Location) {
			return targetValidation{Valid: true}
		}
	}

	if paneIDFound {
		return targetValidation{Valid: false, Reason: "multiplexer pane identity changed"}
	}

	return targetValidation{Valid: false, Reason: "multiplexer pane no longer exists"}
}

func revalidateProcess(
	ctx context.Context,
	session registry.Session,
) (targetValidation, error) {
	proc, found, err := processinfo.Lookup(ctx, session.Process.PID)
	if err != nil {
		return targetValidation{}, fmt.Errorf("find process: %w", err)
	}

	return stopProcessValidation(session, proc, found), nil
}

func stopProcessValidation(
	session registry.Session,
	proc processinfo.Process,
	found bool,
) targetValidation {
	if !found || proc.StartIdentity == "" {
		return targetValidation{Valid: false, Reason: "process no longer exists"}
	}

	if proc.StartIdentity != session.Process.StartIdentity {
		return targetValidation{Valid: false, Reason: "process identity changed"}
	}

	if id, ok := adapters.ResolveProcess(proc); !ok || id != session.Harness {
		return targetValidation{Valid: false, Reason: "process command changed"}
	}

	return targetValidation{Valid: true}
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

func paneInterruptMethod(kind registry.MultiplexerKind) string {
	return string(kind) + "-interrupt"
}

func stopTargetForSession(session registry.Session) (sessionTarget, bool) {
	driver, _ := drivers.Find(session.Location.Kind)
	_, canSendKeys := driver.(mux.KeySender)
	_, canInterrupt := driver.(mux.Interrupter)

	if (canSendKeys || canInterrupt) &&
		session.Location.PaneID != "" && session.Location.ServerID != "" {
		return sessionTarget{
			Method:         paneInterruptMethod(session.Location.Kind),
			ID:             session.Location.PaneID,
			Kind:           session.Location.Kind,
			ServerIdentity: session.Location.ServerID,
		}, true
	}

	if session.Process != nil && session.Process.PID > 0 && !sharedHarnessProcess(session.Harness) {
		return sessionTarget{
			Method: stopMethodProcess,
			ID:     strconv.Itoa(session.Process.PID),
			PID:    session.Process.PID,
		}, true
	}

	return sessionTarget{}, false
}

func sharedHarnessProcess(id registry.Harness) bool {
	rules := adapters.Rules{}

	return rules.Known(id) && !rules.Policy(id).ExclusiveProcess
}
