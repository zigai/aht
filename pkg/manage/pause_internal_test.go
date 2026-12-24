package manage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	errTestInterrupt = errors.New("interrupt failed")
	errTestSubmit    = errors.New("submit failed")
)

type recordedInterrupt struct {
	kind   registry.MultiplexerKind
	server string
	pane   string
}

type recordedSubmit struct {
	kind   registry.MultiplexerKind
	server string
	pane   string
	text   string
}

type recordingPauseSignaler struct {
	validation   targetValidation
	validateErr  error
	validate     func(registry.Session, sessionTarget) (targetValidation, error)
	validated    []string
	interruptErr func(string) error
	submitErr    func(string) error
	interrupts   []recordedInterrupt
	submits      []recordedSubmit
}

func (s *recordingPauseSignaler) ValidateTarget(
	_ context.Context,
	session registry.Session,
	target sessionTarget,
) (targetValidation, error) {
	s.validated = append(s.validated, session.ID)
	if s.validate != nil {
		return s.validate(session, target)
	}

	return s.validation, s.validateErr
}

func (s *recordingPauseSignaler) SendMultiplexerInterrupt(
	_ context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
) error {
	s.interrupts = append(s.interrupts, recordedInterrupt{
		kind:   kind,
		server: serverIdentity,
		pane:   paneID,
	})
	if s.interruptErr != nil {
		return s.interruptErr(paneID)
	}

	return nil
}

func (s *recordingPauseSignaler) SubmitMultiplexerText(
	_ context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
	text string,
) error {
	s.submits = append(s.submits, recordedSubmit{
		kind:   kind,
		server: serverIdentity,
		pane:   paneID,
		text:   text,
	})
	if s.submitErr != nil {
		return s.submitErr(paneID)
	}

	return nil
}

func testPaneSession(
	id string,
	harness registry.Harness,
	presence registry.Presence,
	activity registry.Activity,
	paneID string,
) registry.Session {
	var act *registry.Activity

	if activity != "" {
		a := activity
		act = &a
	}

	return registry.Session{
		ID:      id,
		Harness: harness,
		Location: registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/tmux-test",
			PaneID:   paneID,
		},
		Liveness: registry.NewLiveness(
			presence,
			registry.ActivityValue(act),
			nil,
			time.Time{},
			"",
		),
	}
}

func TestPauseStatePersistenceRoundTripAndClear(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))

	// Missing file returns empty state with no error.
	state, err := ReadPauseState(statePath)
	if err != nil {
		t.Fatalf("ReadPauseState missing file: %v", err)
	}

	if len(state.Sessions) != 0 {
		t.Fatalf("expected empty sessions, got %+v", state.Sessions)
	}

	now := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
	if err := WritePauseState(statePath, PauseState{
		UpdatedAt: now,
		Sessions: []PausedSession{
			{ID: "b", Harness: registry.Harness("codex"), PausedAt: now},
			{ID: "a", Harness: registry.Harness("claude"), PausedAt: now},
			{ID: "a", Harness: registry.Harness("claude"), PausedAt: now},
			{ID: "  ", Harness: registry.Harness("claude"), PausedAt: now},
		},
	}); err != nil {
		t.Fatalf("WritePauseState: %v", err)
	}

	loaded, err := ReadPauseState(statePath)
	if err != nil {
		t.Fatalf("ReadPauseState: %v", err)
	}

	if loaded.Version != pauseStateVersion || len(loaded.Sessions) != 2 ||
		loaded.Sessions[0].ID != "a" || loaded.Sessions[1].ID != "b" {
		t.Fatalf("loaded state = %+v, want sorted deduplicated [a, b]", loaded)
	}

	// Writing an empty set removes the file.
	if err := WritePauseState(statePath, PauseState{UpdatedAt: now, Sessions: nil}); err != nil {
		t.Fatalf("WritePauseState clear: %v", err)
	}

	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected state file to be removed, stat err = %v", err)
	}
}

func TestReadPauseStateRejectsCorruptJSON(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "state.json.paused.json")
	if err := os.WriteFile(statePath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ReadPauseState(statePath)
	if !errors.Is(err, ErrPauseStateCorrupt) {
		t.Fatalf("ReadPauseState corrupt err = %v, want ErrPauseStateCorrupt", err)
	}
}

func TestPauseAndResumeEmptyNoOp(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	signaler := &recordingPauseSignaler{validation: targetValidation{Valid: true}}

	pauseRes, err := PauseSessions(t.Context(), nil, PauseOptions{
		StatePath: statePath,
		signaler:  signaler,
	})
	if err != nil {
		t.Fatalf("PauseSessions empty: %v", err)
	}

	if pauseRes.Pausable != 0 || pauseRes.Paused != 0 || pauseRes.Skipped != 0 ||
		pauseRes.Failed != 0 || len(pauseRes.Results) != 0 {
		t.Fatalf("unexpected empty pause result: %+v", pauseRes)
	}

	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("no-op pause should not create state file, stat err = %v", statErr)
	}

	resumeRes, err := ResumeSessions(t.Context(), nil, ResumeOptions{
		StatePath: statePath,
		signaler:  signaler,
	})
	if err != nil {
		t.Fatalf("ResumeSessions empty: %v", err)
	}

	if resumeRes.Resumable != 0 || resumeRes.Resumed != 0 || resumeRes.Skipped != 0 ||
		resumeRes.Failed != 0 || resumeRes.Remaining != 0 || len(resumeRes.Results) != 0 {
		t.Fatalf("unexpected empty resume result: %+v", resumeRes)
	}

	if len(signaler.interrupts) != 0 || len(signaler.submits) != 0 {
		t.Fatalf(
			"no-op sent signals: interrupts=%+v submits=%+v",
			signaler.interrupts,
			signaler.submits,
		)
	}
}

func TestPauseSessionsInterruptsRunningExcludesSelfAndPersistsState(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	signaler := &recordingPauseSignaler{validation: targetValidation{Valid: true}}
	fixedNow := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	sRun1 := testPaneSession(
		"s-run-1",
		registry.Harness("claude"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%1",
	)
	sRun2 := testPaneSession(
		"s-run-2",
		registry.Harness("codex"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%2",
	)
	sDupPane := testPaneSession(
		"s-run-3-dup",
		registry.Harness("codex"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%2",
	)
	sSelf := testPaneSession(
		"s-self",
		registry.Harness("claude"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%3",
	)
	sIdle := testPaneSession(
		"s-idle",
		registry.Harness("codex"),
		registry.PresenceLive,
		registry.ActivityIdle,
		"%4",
	)
	sGone := testPaneSession(
		"s-gone",
		registry.Harness("codex"),
		registry.PresenceGone,
		registry.ActivityRunning,
		"%5",
	)
	sNoPane := registry.Session{
		ID:      "s-no-pane",
		Harness: registry.Harness("codex"),
		Process: &registry.ProcessIdentity{PID: 42, StartIdentity: "boot:42"},
		Liveness: registry.NewLiveness(
			registry.PresenceLive,
			registry.ActivityRunning,
			nil,
			time.Time{},
			"",
		),
	}

	res, err := PauseSessions(
		t.Context(),
		[]registry.Session{sRun1, sRun2, sDupPane, sSelf, sIdle, sGone, sNoPane},
		PauseOptions{
			StatePath:         statePath,
			ExcludeSessionIDs: []string{"s-self"},
			Now:               func() time.Time { return fixedNow },
			signaler:          signaler,
		},
	)
	if err != nil {
		t.Fatalf("PauseSessions failed: %v", err)
	}

	if res.Pausable != 2 || res.Paused != 2 || res.Skipped != 5 || res.Failed != 0 {
		t.Fatalf("pause result = %+v, want pausable=2 paused=2 skipped=5 failed=0", res)
	}

	if len(signaler.interrupts) != 2 ||
		signaler.interrupts[0].pane != "%1" ||
		signaler.interrupts[1].pane != "%2" {
		t.Fatalf("interrupts = %+v, want %%1 and %%2", signaler.interrupts)
	}

	if len(signaler.submits) != 0 {
		t.Fatalf("pause must not submit text, got %+v", signaler.submits)
	}

	saved, err := ReadPauseState(statePath)
	if err != nil {
		t.Fatalf("ReadPauseState: %v", err)
	}

	gotIDs := []string{}
	for _, entry := range saved.Sessions {
		gotIDs = append(gotIDs, entry.ID)
	}

	if !slices.Equal(gotIDs, []string{"s-run-1", "s-run-2"}) {
		t.Fatalf("saved paused IDs = %v, want [s-run-1 s-run-2]", gotIDs)
	}

	// Second pause merges newly paused sessions without losing earlier ones.
	sRun4 := testPaneSession(
		"s-run-4",
		registry.Harness("pi"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%6",
	)
	if _, err := PauseSessions(t.Context(), []registry.Session{sRun4}, PauseOptions{
		StatePath: statePath,
		Now:       func() time.Time { return fixedNow.Add(time.Minute) },
		signaler:  signaler,
	}); err != nil {
		t.Fatalf("second PauseSessions failed: %v", err)
	}

	saved, err = ReadPauseState(statePath)
	if err != nil {
		t.Fatalf("ReadPauseState after merge: %v", err)
	}

	gotIDs = gotIDs[:0]
	for _, entry := range saved.Sessions {
		gotIDs = append(gotIDs, entry.ID)
	}

	if !slices.Equal(gotIDs, []string{"s-run-1", "s-run-2", "s-run-4"}) {
		t.Fatalf("merged paused IDs = %v, want [s-run-1 s-run-2 s-run-4]", gotIDs)
	}
}

func TestResumeSessionsSkipsDeadUnpausedAndAlreadyRunning(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	if err := WritePauseState(statePath, PauseState{
		UpdatedAt: now,
		Sessions: []PausedSession{
			{ID: "paused-interrupted", Harness: registry.Harness("claude"), PausedAt: now},
			{ID: "paused-waiting", Harness: registry.Harness("codex"), PausedAt: now},
			{ID: "paused-idle", Harness: registry.Harness("pi"), PausedAt: now},
			{ID: "paused-dead-gone", Harness: registry.Harness("codex"), PausedAt: now},
			{ID: "paused-dead-missing", Harness: registry.Harness("codex"), PausedAt: now},
			{ID: "paused-already-running", Harness: registry.Harness("claude"), PausedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	sessions := []registry.Session{
		testPaneSession(
			"paused-interrupted",
			registry.Harness("claude"),
			registry.PresenceLive,
			registry.ActivityInterrupted,
			"%1",
		),
		testPaneSession(
			"paused-waiting",
			registry.Harness("codex"),
			registry.PresenceLive,
			registry.ActivityWaiting,
			"%2",
		),
		testPaneSession(
			"paused-idle",
			registry.Harness("pi"),
			registry.PresenceLive,
			registry.ActivityIdle,
			"%3",
		),
		testPaneSession(
			"paused-dead-gone",
			registry.Harness("codex"),
			registry.PresenceGone,
			registry.ActivityIdle,
			"%4",
		),
		testPaneSession(
			"paused-already-running",
			registry.Harness("claude"),
			registry.PresenceLive,
			registry.ActivityRunning,
			"%5",
		),
		// Live and waiting, but NOT in pause state: must NEVER be resumed!
		testPaneSession(
			"never-paused-waiting",
			registry.Harness("claude"),
			registry.PresenceLive,
			registry.ActivityWaiting,
			"%6",
		),
		testPaneSession(
			"never-paused-idle",
			registry.Harness("codex"),
			registry.PresenceLive,
			registry.ActivityIdle,
			"%7",
		),
	}

	signaler := &recordingPauseSignaler{validation: targetValidation{Valid: true}}

	res, err := ResumeSessions(t.Context(), sessions, ResumeOptions{
		StatePath: statePath,
		Now:       func() time.Time { return now.Add(time.Minute) },
		signaler:  signaler,
	})
	if err != nil {
		t.Fatalf("ResumeSessions failed: %v", err)
	}

	if res.Resumable != 3 || res.Resumed != 3 || res.Skipped != 3 || res.Failed != 0 ||
		res.Remaining != 0 {
		t.Fatalf(
			"resume result = %+v, want resumable=3 resumed=3 skipped=3 failed=0 remaining=0",
			res,
		)
	}

	gotPanes := make([]string, 0, len(signaler.submits))
	for _, sub := range signaler.submits {
		gotPanes = append(gotPanes, sub.pane)
		if sub.text != DefaultResumeMessage {
			t.Fatalf("submitted text = %q, want %q", sub.text, DefaultResumeMessage)
		}
	}

	if !slices.Equal(gotPanes, []string{"%3", "%1", "%2"}) {
		t.Fatalf("resumed panes = %v, want [%%3 %%1 %%2] (sorted by session ID)", gotPanes)
	}

	// Saved pause state file should be cleared since 0 sessions remain.
	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected pause state to be removed after full resume, stat err = %v", statErr)
	}
}

func TestResumeExplicitUnpausedSessionIsRejectedAndNeverSubmitted(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	if err := WritePauseState(statePath, PauseState{
		UpdatedAt: now,
		Sessions: []PausedSession{
			{ID: "paused-one", Harness: registry.Harness("claude"), PausedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	unpaused := testPaneSession(
		"not-paused",
		registry.Harness("claude"),
		registry.PresenceLive,
		registry.ActivityWaiting,
		"%9",
	)
	signaler := &recordingPauseSignaler{validation: targetValidation{Valid: true}}

	res, err := ResumeSessions(t.Context(), []registry.Session{unpaused}, ResumeOptions{
		StatePath:  statePath,
		SessionIDs: []string{"not-paused"},
		signaler:   signaler,
	})
	if err != nil {
		t.Fatalf("ResumeSessions failed: %v", err)
	}

	if res.Resumed != 0 || res.Skipped != 1 || res.Remaining != 1 || len(signaler.submits) != 0 {
		t.Fatalf("unexpected result=%+v submits=%+v", res, signaler.submits)
	}

	if len(res.Results) != 1 || res.Results[0].Reason != "session was not paused" {
		t.Fatalf("result entry = %+v, want reason 'session was not paused'", res.Results)
	}

	// Existing paused session must remain untouched in state file.
	saved, err := ReadPauseState(statePath)
	if err != nil || len(saved.Sessions) != 1 || saved.Sessions[0].ID != "paused-one" {
		t.Fatalf("saved state modified unexpectedly: %+v, err=%v", saved, err)
	}
}

func TestResumeRetainsFailedSessionAndSupportsSubsetAndCustomMessage(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	if err := WritePauseState(statePath, PauseState{
		UpdatedAt: now,
		Sessions: []PausedSession{
			{ID: "s-ok", Harness: registry.Harness("claude"), PausedAt: now},
			{ID: "s-fail", Harness: registry.Harness("codex"), PausedAt: now},
			{ID: "s-later", Harness: registry.Harness("pi"), PausedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	sessions := []registry.Session{
		testPaneSession(
			"s-ok",
			registry.Harness("claude"),
			registry.PresenceLive,
			registry.ActivityInterrupted,
			"%1",
		),
		testPaneSession(
			"s-fail",
			registry.Harness("codex"),
			registry.PresenceLive,
			registry.ActivityInterrupted,
			"%2",
		),
		testPaneSession(
			"s-later",
			registry.Harness("pi"),
			registry.PresenceLive,
			registry.ActivityInterrupted,
			"%3",
		),
	}

	signaler := &recordingPauseSignaler{
		validation: targetValidation{Valid: true},
		submitErr: func(paneID string) error {
			if paneID == "%2" {
				return errTestSubmit
			}

			return nil
		},
	}

	res, err := ResumeSessions(t.Context(), sessions, ResumeOptions{
		StatePath:  statePath,
		SessionIDs: []string{"s-ok", "s-fail"},
		Message:    "please continue",
		signaler:   signaler,
	})
	if !errors.Is(err, ErrResumeFailed) {
		t.Fatalf("err = %v, want ErrResumeFailed", err)
	}

	if res.Resumed != 1 || res.Failed != 1 || res.Remaining != 2 {
		t.Fatalf("result = %+v, want resumed=1 failed=1 remaining=2", res)
	}

	if len(signaler.submits) != 2 || signaler.submits[0].text != "please continue" {
		t.Fatalf("submits = %+v, want custom message", signaler.submits)
	}

	saved, err := ReadPauseState(statePath)
	if err != nil {
		t.Fatal(err)
	}

	gotIDs := make([]string, 0, len(saved.Sessions))
	for _, entry := range saved.Sessions {
		gotIDs = append(gotIDs, entry.ID)
	}

	if !slices.Equal(gotIDs, []string{"s-fail", "s-later"}) {
		t.Fatalf("remaining paused IDs = %v, want [s-fail s-later]", gotIDs)
	}
}

func TestPauseAndResumeDryRunDoesNotSignalOrModifyState(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	signaler := &recordingPauseSignaler{validation: targetValidation{Valid: true}}

	running := testPaneSession(
		"s-run",
		registry.Harness("claude"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%1",
	)

	pauseRes, err := PauseSessions(t.Context(), []registry.Session{running}, PauseOptions{
		StatePath: statePath,
		DryRun:    true,
		signaler:  signaler,
	})
	if err != nil {
		t.Fatalf("PauseSessions dry-run: %v", err)
	}

	if pauseRes.Pausable != 1 || pauseRes.Paused != 0 || !pauseRes.DryRun ||
		len(pauseRes.Results) != 1 || pauseRes.Results[0].Status != "would_pause" {
		t.Fatalf("unexpected pause dry-run result: %+v", pauseRes)
	}

	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pause dry-run created state file: %v", statErr)
	}

	now := time.Now().UTC()
	if err := WritePauseState(statePath, PauseState{
		UpdatedAt: now,
		Sessions: []PausedSession{
			{ID: "s-run", Harness: registry.Harness("claude"), PausedAt: now},
			{ID: "s-dead", Harness: registry.Harness("codex"), PausedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	waiting := testPaneSession(
		"s-run",
		registry.Harness("claude"),
		registry.PresenceLive,
		registry.ActivityInterrupted,
		"%1",
	)

	resumeRes, err := ResumeSessions(t.Context(), []registry.Session{waiting}, ResumeOptions{
		StatePath: statePath,
		DryRun:    true,
		signaler:  signaler,
	})
	if err != nil {
		t.Fatalf("ResumeSessions dry-run: %v", err)
	}

	if resumeRes.Resumable != 1 || resumeRes.Resumed != 0 || resumeRes.Skipped != 1 ||
		resumeRes.Remaining != 2 || !resumeRes.DryRun {
		t.Fatalf("unexpected resume dry-run result: %+v", resumeRes)
	}

	if len(signaler.interrupts) != 0 || len(signaler.submits) != 0 {
		t.Fatalf(
			"dry-run sent signals: interrupts=%+v submits=%+v",
			signaler.interrupts,
			signaler.submits,
		)
	}

	// Both entries must still exist on disk after dry-run.
	saved, err := ReadPauseState(statePath)
	if err != nil || len(saved.Sessions) != 2 {
		t.Fatalf("resume dry-run modified state file: %+v, err=%v", saved, err)
	}
}

func TestPauseReportsInterruptFailureWithoutPersistingFailedSession(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	signaler := &recordingPauseSignaler{
		validation: targetValidation{Valid: true},
		interruptErr: func(string) error {
			return errTestInterrupt
		},
	}

	session := testPaneSession(
		"s-fail",
		registry.Harness("codex"),
		registry.PresenceLive,
		registry.ActivityRunning,
		"%1",
	)

	res, err := PauseSessions(t.Context(), []registry.Session{session}, PauseOptions{
		StatePath: statePath,
		signaler:  signaler,
	})
	if !errors.Is(err, ErrPauseFailed) || res.Failed != 1 || res.Paused != 0 {
		t.Fatalf("result=%+v err=%v, want ErrPauseFailed", res, err)
	}

	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed pause should not persist session, stat err = %v", statErr)
	}
}

func TestResumePreservesConcurrentPauseUpdates(t *testing.T) {
	t.Parallel()

	statePath := PauseStatePath(filepath.Join(t.TempDir(), "state.json"))
	first := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	second := first.Add(time.Minute)

	if err := WritePauseState(statePath, PauseState{
		Version:  pauseStateVersion,
		Sessions: []PausedSession{{ID: "s1", Harness: "codex", PausedAt: first}},
	}); err != nil {
		t.Fatal(err)
	}

	s1 := testPaneSession(
		"s1",
		registry.Harness("codex"),
		registry.PresenceLive,
		registry.ActivityInterrupted,
		"%1",
	)

	var writeErr error

	hooked := &recordingPauseSignaler{
		validation: targetValidation{Valid: true},
	}

	result, err := ResumeSessions(t.Context(), []registry.Session{s1}, ResumeOptions{
		StatePath: statePath,
		signaler: &pauseOnSubmitSignaler{
			recordingPauseSignaler: hooked,
			onSubmit: func() {
				writeErr = mergePauseState(statePath, []PausedSession{
					{ID: "s1", Harness: "codex", PausedAt: second},
					{ID: "s2", Harness: "codex", PausedAt: second},
				}, second)
			},
		},
	})
	if err != nil || writeErr != nil {
		t.Fatalf("ResumeSessions err=%v concurrent merge err=%v", err, writeErr)
	}

	if result.Remaining != 2 {
		t.Fatalf("remaining = %d, want 2", result.Remaining)
	}

	state, err := ReadPauseState(statePath)
	if err != nil {
		t.Fatal(err)
	}

	if len(state.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want both re-paused s1 and new s2", state.Sessions)
	}
}

type pauseOnSubmitSignaler struct {
	*recordingPauseSignaler

	onSubmit func()
}

func (s *pauseOnSubmitSignaler) SubmitMultiplexerText(
	ctx context.Context,
	kind registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
	text string,
) error {
	s.onSubmit()
	return s.recordingPauseSignaler.SubmitMultiplexerText(ctx, kind, serverIdentity, paneID, text)
}
