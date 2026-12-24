package manage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/mux/drivers"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	// DefaultResumeMessage is submitted to a paused session when no custom
	// resume message is configured.
	DefaultResumeMessage = "Continue."

	pauseStateVersion  = 1
	maxPauseStateBytes = 1 << 20
	pauseStateFileMode = 0o600
	pauseStateDirMode  = 0o700
)

var (
	ErrPauseFailed         = errors.New("one or more sessions failed to pause")
	ErrResumeFailed        = errors.New("one or more sessions failed to resume")
	ErrPauseStateCorrupt   = errors.New("invalid pause state file")
	errPauseStateTooLarge  = errors.New("pause state exceeds 1 MiB")
	errNoPaneSubmit        = errors.New("multiplexer cannot submit text to a pane")
	errUnknownPauseMethod  = errors.New("unknown pause method")
	errUnknownResumeMethod = errors.New("unknown resume method")
)

type PausedSession struct {
	ID       string           `json:"id"`
	Harness  registry.Harness `json:"harness"`
	PausedAt time.Time        `json:"paused_at"`
}

type PauseState struct {
	Version   int             `json:"version"`
	UpdatedAt time.Time       `json:"updated_at"`
	Sessions  []PausedSession `json:"sessions"`
}

//exhaustruct:optional
type PauseOptions struct {
	StatePath         string
	ExcludeSessionIDs []string
	DryRun            bool
	Now               func() time.Time
	signaler          pauseSignaler
}

type PauseResult struct {
	//exhaustruct:optional
	Pausable int `json:"pausable"`
	//exhaustruct:optional
	Paused int `json:"paused"`
	//exhaustruct:optional
	Skipped int `json:"skipped"`
	//exhaustruct:optional
	Failed int `json:"failed"`
	//exhaustruct:optional
	DryRun bool `json:"dry_run,omitempty"`
	//exhaustruct:optional
	StatePath string               `json:"state_path,omitempty"`
	Results   []PauseSessionResult `json:"results"`
}

type PauseSessionResult struct {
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

//exhaustruct:optional
type ResumeOptions struct {
	StatePath  string
	SessionIDs []string
	Message    string
	DryRun     bool
	Now        func() time.Time
	signaler   pauseSignaler
}

type ResumeResult struct {
	//exhaustruct:optional
	Resumable int `json:"resumable"`
	//exhaustruct:optional
	Resumed int `json:"resumed"`
	//exhaustruct:optional
	Skipped int `json:"skipped"`
	//exhaustruct:optional
	Failed int `json:"failed"`
	//exhaustruct:optional
	Remaining int `json:"remaining"`
	//exhaustruct:optional
	DryRun bool `json:"dry_run,omitempty"`
	//exhaustruct:optional
	StatePath string                `json:"state_path,omitempty"`
	Results   []ResumeSessionResult `json:"results"`
}

type ResumeSessionResult struct {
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

type pauseSignaler interface {
	ValidateTarget(
		ctx context.Context,
		session registry.Session,
		target sessionTarget,
	) (targetValidation, error)
	SendMultiplexerInterrupt(
		ctx context.Context,
		kind registry.MultiplexerKind,
		serverIdentity string,
		paneID string,
	) error
	SubmitMultiplexerText(
		ctx context.Context,
		kind registry.MultiplexerKind,
		serverIdentity string,
		paneID string,
		text string,
	) error
}

type defaultPauseSignaler struct{}

// PauseStatePath returns the paused-session sidecar path for storePath.
// An empty storePath resolves against [registry.DefaultStorePath].
func PauseStatePath(storePath string) string {
	if storePath == "" {
		storePath = registry.DefaultStorePath()
	}

	return storePath + ".paused.json"
}

// ReadPauseState reads the persisted paused session set at path. A missing file
// returns an empty state and nil error.
func ReadPauseState(path string) (PauseState, error) {
	empty := PauseState{
		Version:   pauseStateVersion,
		UpdatedAt: time.Time{},
		Sessions:  []PausedSession{},
	}

	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}

	if err != nil {
		return empty, fmt.Errorf("open pause state: %w", err)
	}

	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, maxPauseStateBytes+1))
	if err != nil {
		return empty, fmt.Errorf("read pause state: %w", err)
	}

	if len(data) > maxPauseStateBytes {
		return empty, fmt.Errorf("%w: %w", ErrPauseStateCorrupt, errPauseStateTooLarge)
	}

	var state PauseState
	if err := json.Unmarshal(data, &state); err != nil {
		return empty, fmt.Errorf("%w: %w", ErrPauseStateCorrupt, err)
	}

	state.Version = cmp.Or(state.Version, pauseStateVersion)
	state.Sessions = normalizePausedSessions(state.Sessions)

	return state, nil
}

// WritePauseState atomically writes state to path, or removes path when state
// has no paused sessions.
func WritePauseState(path string, state PauseState) error {
	normalized := normalizePausedSessions(state.Sessions)
	if len(normalized) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove empty pause state: %w", err)
		}

		return nil
	}

	payload := PauseState{
		Version:   pauseStateVersion,
		UpdatedAt: state.UpdatedAt,
		Sessions:  normalized,
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pause state: %w", err)
	}

	data = append(data, '\n')

	return writePauseStateFile(path, data)
}

func writePauseStateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, pauseStateDirMode); err != nil {
		return fmt.Errorf("create pause state directory: %w", err)
	}

	temp, err := os.CreateTemp(dir, ".aht-paused-*")
	if err != nil {
		return fmt.Errorf("create temporary pause state: %w", err)
	}

	defer func() { _ = os.Remove(temp.Name()) }()

	if err := writePauseTempFile(temp, data); err != nil {
		return err
	}

	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("publish pause state: %w", err)
	}

	return syncPauseStateDir(dir)
}

func writePauseTempFile(file *os.File, data []byte) error {
	if err := file.Chmod(pauseStateFileMode); err != nil {
		return errors.Join(fmt.Errorf("set pause state permissions: %w", err), file.Close())
	}

	if _, err := file.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write pause state: %w", err), file.Close())
	}

	if err := file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync pause state: %w", err), file.Close())
	}

	if err := file.Close(); err != nil {
		return fmt.Errorf("close pause state: %w", err)
	}

	return nil
}

// PauseSessions cleanly interrupts every valid live, running session in
// sessions and merges the paused session IDs into the persisted pause state.
func PauseSessions(
	ctx context.Context,
	sessions []registry.Session,
	opts PauseOptions,
) (PauseResult, error) {
	signaler := opts.signaler
	if signaler == nil {
		signaler = defaultPauseSignaler{}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	statePath := opts.StatePath
	if statePath == "" {
		statePath = PauseStatePath("")
	}

	excluded := make(map[string]bool, len(opts.ExcludeSessionIDs))
	for _, id := range opts.ExcludeSessionIDs {
		if id != "" {
			excluded[id] = true
		}
	}

	ordered := sortedUniqueSessions(sessions)

	result := PauseResult{
		DryRun:    opts.DryRun,
		StatePath: statePath,
		Results:   make([]PauseSessionResult, 0, len(ordered)),
	}
	seenTargets := make(map[string]bool, len(ordered))
	newlyPaused := make([]PausedSession, 0, len(ordered))

	for _, session := range ordered {
		if ctx.Err() != nil {
			break
		}

		entry, paused := pauseOneSession(
			ctx,
			session,
			opts.DryRun,
			excluded,
			signaler,
			seenTargets,
			&result,
		)
		result.Results = append(result.Results, entry)

		if paused {
			newlyPaused = append(newlyPaused, PausedSession{
				ID:       session.ID,
				Harness:  session.Harness,
				PausedAt: nowFn().UTC(),
			})
		}
	}

	var persistErr error
	if !opts.DryRun && len(newlyPaused) > 0 {
		persistErr = mergePauseState(statePath, newlyPaused, nowFn().UTC())
	}

	return finalizePauseResult(ctx, result, persistErr)
}

func pauseOneSession(
	ctx context.Context,
	session registry.Session,
	dryRun bool,
	excluded map[string]bool,
	signaler pauseSignaler,
	seenTargets map[string]bool,
	summary *PauseResult,
) (PauseSessionResult, bool) {
	entry := PauseSessionResult{
		ID:       session.ID,
		Harness:  session.Harness,
		Presence: session.Presence(),
		Activity: session.Activity(),
		Status:   "skipped",
	}

	if reason, skip := pauseSkipReason(session, excluded); skip {
		entry.Reason = reason
		summary.Skipped++

		return entry, false
	}

	target, ok := pauseTargetForSession(session)
	if !ok {
		entry.Reason = "no pause target"
		summary.Skipped++

		return entry, false
	}

	entry.Method = target.Method
	entry.Target = target.ID

	validation, err := signaler.ValidateTarget(ctx, session, target)
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry, false
	}

	if !validation.Valid {
		entry.Reason = validation.Reason
		summary.Skipped++

		return entry, false
	}

	key := targetDeduplicationKey(target)
	if seenTargets[key] {
		entry.Reason = "duplicate target"
		summary.Skipped++

		return entry, false
	}

	seenTargets[key] = true
	summary.Pausable++

	if dryRun {
		entry.Status = "would_pause"

		return entry, false
	}

	if err := signaler.SendMultiplexerInterrupt(
		ctx,
		target.Kind,
		target.ServerIdentity,
		target.ID,
	); err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry, false
	}

	entry.Status = "paused"
	summary.Paused++

	return entry, true
}

func pauseSkipReason(session registry.Session, excluded map[string]bool) (string, bool) {
	if session.Presence() != registry.PresenceLive {
		return "session is not live", true
	}

	if registry.ActivityValue(session.Activity()) != registry.ActivityRunning {
		return "session is not running", true
	}

	if excluded[session.ID] {
		return "current caller session", true
	}

	return "", false
}

func mergePauseState(statePath string, newlyPaused []PausedSession, updatedAt time.Time) error {
	return withPauseStateLock(statePath, func() error {
		existing, err := ReadPauseState(statePath)
		if err != nil {
			return err
		}

		merged := make(map[string]PausedSession, len(existing.Sessions)+len(newlyPaused))
		for _, entry := range existing.Sessions {
			merged[entry.ID] = entry
		}

		for _, entry := range newlyPaused {
			merged[entry.ID] = entry
		}

		list := make([]PausedSession, 0, len(merged))
		for _, entry := range merged {
			list = append(list, entry)
		}

		return WritePauseState(statePath, PauseState{
			Version:   pauseStateVersion,
			UpdatedAt: updatedAt,
			Sessions:  list,
		})
	})
}

func finalizePauseResult(
	ctx context.Context,
	result PauseResult,
	persistErr error,
) (PauseResult, error) {
	var errs []error
	if result.Failed > 0 {
		errs = append(errs, ErrPauseFailed)
	}

	if persistErr != nil {
		errs = append(errs, persistErr)
	}

	if err := ctx.Err(); err != nil {
		errs = append(errs, fmt.Errorf("pause sessions: %w", err))
	}

	return result, errors.Join(errs...)
}

// ResumeSessions reads the persisted paused session set, submits a resume
// prompt only to paused sessions that are still live and waiting, and updates
// or clears the saved paused state.
func ResumeSessions(
	ctx context.Context,
	sessions []registry.Session,
	opts ResumeOptions,
) (ResumeResult, error) {
	signaler := opts.signaler
	if signaler == nil {
		signaler = defaultPauseSignaler{}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	statePath := opts.StatePath
	if statePath == "" {
		statePath = PauseStatePath("")
	}

	message := strings.TrimSpace(opts.Message)
	if message == "" {
		message = DefaultResumeMessage
	}

	state, err := ReadPauseState(statePath)
	if err != nil {
		return ResumeResult{
			DryRun:    opts.DryRun,
			StatePath: statePath,
			Results:   []ResumeSessionResult{},
		}, err
	}

	sessionsByID := indexRegistrySessions(sessions)
	pausedByID := indexPausedSessions(state.Sessions)
	removed := make(map[string]time.Time)

	targets := selectResumeTargets(state.Sessions, opts.SessionIDs)

	result := ResumeResult{
		DryRun:    opts.DryRun,
		StatePath: statePath,
		Results:   make([]ResumeSessionResult, 0, len(targets)),
	}
	seenTargets := make(map[string]bool, len(targets))

	for _, id := range targets {
		if ctx.Err() != nil {
			break
		}

		paused, isPaused := pausedByID[id]
		if !isPaused {
			result.Results = append(result.Results, skippedUnpausedResult(id, sessionsByID))
			result.Skipped++

			continue
		}

		entry, keep := resumeOneSession(
			ctx,
			paused,
			sessionsByID,
			opts.DryRun,
			message,
			signaler,
			seenTargets,
			&result,
		)
		result.Results = append(result.Results, entry)

		if !opts.DryRun && !keep {
			removed[paused.ID] = paused.PausedAt
		}
	}

	result.Remaining = len(pausedByID) - len(removed)

	var persistErr error

	if !opts.DryRun && len(removed) > 0 {
		var remainingCount int

		remainingCount, persistErr = updateRemainingPauseState(
			statePath,
			removed,
			nowFn().UTC(),
		)
		if persistErr == nil {
			result.Remaining = remainingCount
		}
	}

	return finalizeResumeResult(ctx, result, persistErr)
}

func resumeOneSession(
	ctx context.Context,
	paused PausedSession,
	sessionsByID map[string]registry.Session,
	dryRun bool,
	message string,
	signaler pauseSignaler,
	seenTargets map[string]bool,
	summary *ResumeResult,
) (ResumeSessionResult, bool) {
	session, found := sessionsByID[paused.ID]
	if !found {
		summary.Skipped++

		return ResumeSessionResult{
			ID:       paused.ID,
			Harness:  paused.Harness,
			Presence: registry.PresenceGone,
			Activity: nil,
			Status:   "skipped",
			Reason:   "session no longer exists",
		}, false
	}

	entry := ResumeSessionResult{
		ID:       session.ID,
		Harness:  session.Harness,
		Presence: session.Presence(),
		Activity: session.Activity(),
		Status:   "skipped",
	}

	if reason, keep, skip := resumeSkipReason(session); skip {
		entry.Reason = reason
		summary.Skipped++

		return entry, keep
	}

	target, ok := resumeTargetForSession(session)
	if !ok {
		entry.Reason = "no resume target"
		summary.Skipped++

		return entry, false
	}

	entry.Method = target.Method
	entry.Target = target.ID

	validation, err := signaler.ValidateTarget(ctx, session, target)
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry, true
	}

	if !validation.Valid {
		entry.Reason = validation.Reason
		summary.Skipped++

		return entry, !validationIndicatesGone(validation.Reason)
	}

	key := targetDeduplicationKey(target)
	if seenTargets[key] {
		entry.Reason = "duplicate target"
		summary.Skipped++

		return entry, false
	}

	seenTargets[key] = true
	summary.Resumable++

	if dryRun {
		entry.Status = "would_resume"

		return entry, true
	}

	if err := signaler.SubmitMultiplexerText(
		ctx,
		target.Kind,
		target.ServerIdentity,
		target.ID,
		message,
	); err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		summary.Failed++

		return entry, true
	}

	entry.Status = "resumed"
	summary.Resumed++

	return entry, false
}

func resumeSkipReason(session registry.Session) (string, bool, bool) {
	if session.Presence() != registry.PresenceLive {
		return "session is not live", false, true
	}

	switch registry.ActivityValue(session.Activity()) {
	case registry.ActivityIdle, registry.ActivityInterrupted, registry.ActivityWaiting:
		return "", false, false
	case registry.ActivityRunning:
		return "session is already running", false, true
	case registry.ActivityFailed, registry.ActivityUnknown:
		return "session is not waiting", true, true
	default:
		return "session is not waiting", true, true
	}
}

func validationIndicatesGone(reason string) bool {
	switch reason {
	case "multiplexer pane no longer exists",
		"multiplexer pane identity changed",
		"process no longer exists",
		"process identity changed",
		"process command changed":
		return true
	default:
		return false
	}
}

func skippedUnpausedResult(
	id string,
	sessionsByID map[string]registry.Session,
) ResumeSessionResult {
	entry := ResumeSessionResult{
		ID:       id,
		Harness:  "",
		Presence: registry.PresenceUnknown,
		Activity: nil,
		Status:   "skipped",
		Reason:   "session was not paused",
	}
	if session, ok := sessionsByID[id]; ok {
		entry.Harness = session.Harness
		entry.Presence = session.Presence()
		entry.Activity = session.Activity()
	}

	return entry
}

func updateRemainingPauseState(
	statePath string,
	removed map[string]time.Time,
	updatedAt time.Time,
) (int, error) {
	remainingCount := 0

	err := withPauseStateLock(statePath, func() error {
		current, err := ReadPauseState(statePath)
		if err != nil {
			return err
		}

		list := make([]PausedSession, 0, len(current.Sessions))
		for _, entry := range current.Sessions {
			if seenAt, drop := removed[entry.ID]; drop && entry.PausedAt.Equal(seenAt) {
				continue
			}

			list = append(list, entry)
		}

		remainingCount = len(list)

		return WritePauseState(statePath, PauseState{
			Version:   pauseStateVersion,
			UpdatedAt: updatedAt,
			Sessions:  list,
		})
	})

	return remainingCount, err
}

func finalizeResumeResult(
	ctx context.Context,
	result ResumeResult,
	persistErr error,
) (ResumeResult, error) {
	var errs []error
	if result.Failed > 0 {
		errs = append(errs, ErrResumeFailed)
	}

	if persistErr != nil {
		errs = append(errs, persistErr)
	}

	if err := ctx.Err(); err != nil {
		errs = append(errs, fmt.Errorf("resume sessions: %w", err))
	}

	return result, errors.Join(errs...)
}

func (defaultPauseSignaler) ValidateTarget(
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

	driver, ok := drivers.Find(target.Kind)
	if !ok {
		return targetValidation{}, fmt.Errorf("%w: %q", errUnknownPauseMethod, target.Method)
	}

	switch target.Method {
	case paneInterruptMethod(target.Kind):
		if _, canInterrupt := driver.(mux.Interrupter); !canInterrupt {
			return targetValidation{}, fmt.Errorf(
				"%w: %q",
				errUnknownPauseMethod,
				target.Method,
			)
		}
	case paneResumeMethod(target.Kind):
		if _, canSubmit := driver.(mux.Submitter); !canSubmit {
			return targetValidation{}, fmt.Errorf(
				"%w: %q",
				errUnknownResumeMethod,
				target.Method,
			)
		}
	default:
		return targetValidation{}, fmt.Errorf("%w: %q", errUnknownPauseMethod, target.Method)
	}

	return validatePaneTarget(ctx, session, driver)
}

func (defaultPauseSignaler) SendMultiplexerInterrupt(
	ctx context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
) error {
	driver, _ := drivers.Find(kind)

	interrupter, ok := driver.(mux.Interrupter)
	if !ok {
		return fmt.Errorf("%w: %q", errNoPaneInterrupt, kind)
	}

	if err := interrupter.SendInterrupt(ctx, serverIdentity, paneID); err != nil {
		return fmt.Errorf("send multiplexer interrupt: %w", err)
	}

	return nil
}

func (defaultPauseSignaler) SubmitMultiplexerText(
	ctx context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
	text string,
) error {
	driver, _ := drivers.Find(kind)

	submitter, ok := driver.(mux.Submitter)
	if !ok {
		return fmt.Errorf("%w: %q", errNoPaneSubmit, kind)
	}

	if err := submitter.SubmitText(ctx, serverIdentity, paneID, text); err != nil {
		return fmt.Errorf("submit multiplexer text: %w", err)
	}

	return nil
}

func paneResumeMethod(kind registry.MultiplexerKind) string {
	return string(kind) + "-submit"
}

func pauseTargetForSession(session registry.Session) (sessionTarget, bool) {
	if session.Location.PaneID == "" || session.Location.ServerID == "" {
		return sessionTarget{}, false
	}

	driver, ok := drivers.Find(session.Location.Kind)
	if !ok {
		return sessionTarget{}, false
	}

	if _, canInterrupt := driver.(mux.Interrupter); !canInterrupt {
		return sessionTarget{}, false
	}

	return sessionTarget{
		Method:         paneInterruptMethod(session.Location.Kind),
		ID:             session.Location.PaneID,
		Kind:           session.Location.Kind,
		ServerIdentity: session.Location.ServerID,
	}, true
}

func resumeTargetForSession(session registry.Session) (sessionTarget, bool) {
	if session.Location.PaneID == "" || session.Location.ServerID == "" {
		return sessionTarget{}, false
	}

	driver, ok := drivers.Find(session.Location.Kind)
	if !ok {
		return sessionTarget{}, false
	}

	if _, canSubmit := driver.(mux.Submitter); !canSubmit {
		return sessionTarget{}, false
	}

	return sessionTarget{
		Method:         paneResumeMethod(session.Location.Kind),
		ID:             session.Location.PaneID,
		Kind:           session.Location.Kind,
		ServerIdentity: session.Location.ServerID,
	}, true
}

func targetDeduplicationKey(target sessionTarget) string {
	return target.Method + "\x00" + target.ServerIdentity + "\x00" + target.ID
}

func sortedUniqueSessions(sessions []registry.Session) []registry.Session {
	ordered := append([]registry.Session(nil), sessions...)
	sort.Slice(ordered, func(i int, j int) bool { return ordered[i].ID < ordered[j].ID })

	unique := make([]registry.Session, 0, len(ordered))
	seen := make(map[string]bool, len(ordered))

	for _, session := range ordered {
		if seen[session.ID] {
			continue
		}

		seen[session.ID] = true
		unique = append(unique, session)
	}

	return unique
}

func normalizePausedSessions(sessions []PausedSession) []PausedSession {
	if len(sessions) == 0 {
		return []PausedSession{}
	}

	byID := make(map[string]PausedSession, len(sessions))
	for _, entry := range sessions {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}

		entry.ID = id
		byID[id] = entry
	}

	out := make([]PausedSession, 0, len(byID))
	for _, entry := range byID {
		out = append(out, entry)
	}

	sort.Slice(out, func(i int, j int) bool { return out[i].ID < out[j].ID })

	return out
}

func indexRegistrySessions(sessions []registry.Session) map[string]registry.Session {
	indexed := make(map[string]registry.Session, len(sessions))
	for _, session := range sessions {
		indexed[session.ID] = session
	}

	return indexed
}

func indexPausedSessions(sessions []PausedSession) map[string]PausedSession {
	indexed := make(map[string]PausedSession, len(sessions))
	for _, entry := range sessions {
		indexed[entry.ID] = entry
	}

	return indexed
}

func selectResumeTargets(paused []PausedSession, requested []string) []string {
	if len(requested) == 0 {
		ids := make([]string, 0, len(paused))
		for _, entry := range paused {
			ids = append(ids, entry.ID)
		}

		slices.Sort(ids)

		return ids
	}

	seen := make(map[string]bool, len(requested))
	ids := make([]string, 0, len(requested))

	for _, raw := range requested {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}

		seen[id] = true
		ids = append(ids, id)
	}

	slices.Sort(ids)

	return ids
}
