package observer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestResultStringIncludesDegradedStateAndError(t *testing.T) {
	t.Parallel()

	result := Result{
		Observations: 1,
		Sessions:     2,
		Processes:    3,
		Panes:        4,
		Degraded:     true,
		Error:        "pane inventory unavailable",
	}

	text := result.String()
	if !strings.Contains(text, "degraded=true") ||
		!strings.Contains(text, `error="pane inventory unavailable"`) {
		t.Fatalf("result string = %q", text)
	}
}

var errFailGoneObservation = errors.New("fail gone observation once")

type failGoneOnceStore struct {
	Store

	failed bool
}

func (store *failGoneOnceStore) ObserveBatch(
	ctx context.Context,
	observations []registry.Observation,
) ([]registry.Session, error) {
	if !store.failed {
		for _, observation := range observations {
			if observation.Present() != nil && !*observation.Present() {
				store.failed = true
				return nil, errFailGoneObservation
			}
		}
	}

	sessions, err := store.Store.ObserveBatch(ctx, observations)
	if err != nil {
		return nil, fmt.Errorf("delegate gone-observation store: %w", err)
	}

	return sessions, nil
}

type conflictObservationStore struct {
	Store

	conflictPID int
	enabled     bool
	batchOnly   bool
}

func (store *conflictObservationStore) Observe(
	ctx context.Context,
	observation registry.Observation,
) (registry.Session, error) {
	if !store.batchOnly && store.conflicts(observation) {
		return registry.Session{}, registry.ErrObservationConflict
	}

	session, err := store.Store.Observe(ctx, observation)
	if err != nil {
		return registry.Session{}, fmt.Errorf("delegate conflict observation: %w", err)
	}

	return session, nil
}

func (store *conflictObservationStore) ObserveBatch(
	ctx context.Context,
	observations []registry.Observation,
) ([]registry.Session, error) {
	if slices.ContainsFunc(observations, store.conflicts) {
		return nil, registry.ErrObservationConflict
	}

	sessions, err := store.Store.ObserveBatch(ctx, observations)
	if err != nil {
		return nil, fmt.Errorf("delegate conflict observation batch: %w", err)
	}

	return sessions, nil
}

func (store *conflictObservationStore) conflicts(observation registry.Observation) bool {
	return store.enabled && observation.ProcessIdentity() != nil &&
		observation.ProcessIdentity().PID == store.conflictPID
}

func requireOnlySessionPresence(t *testing.T, store Store, want registry.Presence) {
	t.Helper()

	sessions, err := store.List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 || sessions[0].Presence() != want {
		t.Fatalf("sessions = %#v, want one %s session", sessions, want)
	}
}

// requireNoSessions asserts that a process-only session was removed from the
// registry when it went gone.
func requireNoSessions(t *testing.T, store Store) {
	t.Helper()

	sessions, err := store.List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 0 {
		t.Fatalf("sessions = %#v, want gone process-only session removed", sessions)
	}
}

func assertDegradedResult(
	t *testing.T,
	result Result,
	err error,
	targetErr error,
	expectedSubstrings ...string,
) {
	t.Helper()

	if !errors.Is(err, targetErr) || !result.Degraded ||
		!strings.Contains(result.Error, targetErr.Error()) {
		t.Fatalf(
			"RunOnce() error = %v, result = %#v, want degraded result wrapping %v",
			err,
			result,
			targetErr,
		)
	}

	for _, substr := range expectedSubstrings {
		if !strings.Contains(result.Error, substr) {
			t.Fatalf("result.Error = %q, want substring %q", result.Error, substr)
		}
	}
}

func assertDegradedHealth(
	t *testing.T,
	health Health,
	targetErr error,
	expectedSubstrings ...string,
) {
	t.Helper()

	if !health.Degraded || !strings.Contains(health.LastEnumerationError, targetErr.Error()) {
		t.Fatalf("watcher health = %#v, want degraded with error %v", health, targetErr)
	}

	for _, substr := range expectedSubstrings {
		if !strings.Contains(health.LastEnumerationError, substr) {
			t.Fatalf(
				"health.LastEnumerationError = %q, want substring %q",
				health.LastEnumerationError,
				substr,
			)
		}
	}
}

func assertGoneCount(t *testing.T, result Result, wantGone int) {
	t.Helper()

	if result.Gone != wantGone {
		t.Fatalf("result gone = %d, want %d (result = %#v)", result.Gone, wantGone, result)
	}
}

func assertPartialSuccessCounters(t *testing.T, result Result, wantPresent int) {
	t.Helper()

	if result.Present != wantPresent {
		t.Fatalf("RunOnce() result = %#v, want %d processes observed", result, wantPresent)
	}

	if result.Observations == 0 || result.Sessions == 0 || result.Changed == 0 {
		t.Fatalf("partial-success counters = %#v, want persisted independent observation", result)
	}
}

func TestObserverDefaultMissingRequiresTwoSnapshots(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)
	process := processinfo.Process{
		PID:            1234,
		PPID:           1,
		ProcessGroupID: 1234,
		StartIdentity:  "boot:A",
		Executable:     "/usr/bin/codex",
		CWD:            "/work",
		TTY:            "/dev/pts/1",
	}
	processes := []processinfo.Process{process}
	watcher := New(
		Options{
			StorePath:   path,
			Now:         func() time.Time { return at },
			ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
			PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		},
	)

	first, err := watcher.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if first.Present != 1 || first.Gone != 0 {
		t.Fatalf("first result: %#v", first)
	}

	sessions, err := registry.NewJournal(path, adapters.Rules{}).
		List(context.Background(), registry.Filter{})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("present sessions: %v %#v", err, sessions)
	}

	session := sessions[0]
	if session.Presence() != registry.PresenceLive || session.Activity() == nil ||
		*session.Activity() != registry.ActivityUnknown {
		t.Fatalf("present session: %#v", session)
	}

	processes = nil
	at = at.Add(time.Second)

	second, err := watcher.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if second.Gone != 0 {
		t.Fatalf("one miss marked gone: %#v", second)
	}

	at = at.Add(time.Second)

	third, err := watcher.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if third.Gone != 1 {
		t.Fatalf("second miss did not mark gone: %#v", third)
	}
	// A gone process-only session protects nothing, so it is removed.
	if _, err := registry.NewJournal(path, adapters.Rules{}).
		Get(context.Background(), session.ID); !errors.Is(
		err,
		registry.ErrSessionNotFound,
	) {
		t.Fatalf("gone process-only session lookup error = %v, want not found", err)
	}
}

func TestObserverRetriesFailedGoneObservationAndEvictsTrackedProcess(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	baseStore := registry.NewJournal(path, adapters.Rules{})
	store := &failGoneOnceStore{Store: baseStore}
	at := time.Now().UTC().Add(-time.Minute)
	process := processinfo.Process{
		PID:            1234,
		PPID:           1,
		ProcessGroupID: 1234,
		StartIdentity:  "boot:A",
		Executable:     "/usr/bin/codex",
		CWD:            "/work",
		TTY:            "/dev/pts/1",
	}
	processes := []processinfo.Process{process}

	watcher := New(Options{
		Store: store,
		Now:   func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return processes, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	processes = nil
	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	at = at.Add(time.Second)
	failed, err := watcher.RunOnce(context.Background())
	assertDegradedResult(t, failed, err, errFailGoneObservation, "recording observation batch")
	assertDegradedHealth(t, watcher.Health(), errFailGoneObservation, "recording observation batch")
	assertGoneCount(t, failed, 1)

	at = at.Add(time.Second)

	retried, err := watcher.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	assertGoneCount(t, retried, 1)
	requireNoSessions(t, baseStore)
}

func TestObserverConflictDoesNotBlockIndependentObservation(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	baseStore := registry.NewJournal(path, adapters.Rules{})
	store := &conflictObservationStore{Store: baseStore, conflictPID: 1234, enabled: true}
	at := time.Now().UTC().Add(-time.Minute)
	processes := []processinfo.Process{
		{
			PID:            1234,
			PPID:           1,
			ProcessGroupID: 1234,
			StartIdentity:  "boot:A",
			Executable:     "/usr/bin/codex",
			CWD:            "/conflict",
			TTY:            "/dev/pts/1",
		},
		{
			PID:            5678,
			PPID:           1,
			ProcessGroupID: 5678,
			StartIdentity:  "boot:B",
			Executable:     "/usr/bin/codex",
			CWD:            "/valid",
			TTY:            "/dev/pts/2",
		},
	}
	watcher := New(Options{
		Store:       store,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})

	result, err := watcher.RunOnce(context.Background())
	assertDegradedResult(t, result, err, registry.ErrObservationConflict)
	assertDegradedHealth(t, watcher.Health(), registry.ErrObservationConflict)
	assertPartialSuccessCounters(t, result, 2)

	sessions, listErr := baseStore.List(context.Background(), registry.Filter{})
	if listErr != nil {
		t.Fatal(listErr)
	}

	if len(sessions) != 1 || sessions[0].Process == nil || sessions[0].Process.PID != 5678 {
		t.Fatalf(
			"sessions after conflicted cycle = %#v, want independent process persisted",
			sessions,
		)
	}
}

func TestObserverRunWithResultsDeliversDegradedResultOnStoreFailure(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	baseStore := registry.NewJournal(path, adapters.Rules{})
	store := &failGoneOnceStore{Store: baseStore}
	at := time.Now().UTC().Add(-time.Minute)
	process := processinfo.Process{
		PID:            1234,
		PPID:           1,
		ProcessGroupID: 1234,
		StartIdentity:  "boot:A",
		Executable:     "/usr/bin/codex",
		CWD:            "/work",
		TTY:            "/dev/pts/1",
	}
	processes := []processinfo.Process{process}

	watcher := New(Options{
		Store: store,
		Now:   func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return processes, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	processes = nil
	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	at = at.Add(time.Second)

	var streamed []Result

	ctx, cancel := context.WithCancel(context.Background())
	handle := func(r Result) error {
		streamed = append(streamed, r)

		cancel()

		return nil
	}
	_ = watcher.RunWithResults(ctx, handle)

	if len(streamed) != 1 {
		t.Fatalf("streamed results = %d, want 1", len(streamed))
	}

	r := streamed[0]
	if !r.Degraded || !strings.Contains(r.Error, errFailGoneObservation.Error()) ||
		!strings.Contains(r.Error, "recording observation batch") ||
		r.Gone != 1 {
		t.Fatalf("streamed result = %#v, want degraded with error and gone counter", r)
	}

	health := watcher.Health()
	if !health.Degraded ||
		!strings.Contains(health.LastEnumerationError, errFailGoneObservation.Error()) ||
		!strings.Contains(health.LastEnumerationError, "recording observation batch") {
		t.Fatalf("watcher health = %#v, want degraded with observation error", health)
	}
}

func TestObserverPreservesAtomicConflictAfterSuccessfulIndividualRetries(t *testing.T) {
	t.Parallel()

	store := &conflictObservationStore{
		Store: registry.NewJournal(
			filepath.Join(t.TempDir(), "sessions.json"),
			adapters.Rules{},
		),
		conflictPID: 1234,
		enabled:     true,
		batchOnly:   true,
	}
	watcher := New(Options{
		Store: store,
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return []processinfo.Process{{
				PID: 1234, PPID: 1, ProcessGroupID: 1234, StartIdentity: "boot:A",
				Executable: "/usr/bin/codex", CWD: "/work", TTY: "/dev/pts/1",
			}}, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})

	result, err := watcher.RunOnce(context.Background())
	if !errors.Is(err, registry.ErrObservationConflict) {
		t.Fatalf("RunOnce() error = %v, want original atomic conflict", err)
	}

	if result.Sessions == 0 {
		t.Fatalf("successful individual retries were not recorded: result=%#v", result)
	}
}

func TestObserverTracksProcessesCommittedDuringConflictRecovery(t *testing.T) {
	t.Parallel()

	baseStore := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	store := &conflictObservationStore{Store: baseStore, conflictPID: 1234, enabled: true}
	at := time.Now().UTC().Add(-time.Minute)
	processes := []processinfo.Process{
		{
			PID:            1234,
			PPID:           1,
			ProcessGroupID: 1234,
			StartIdentity:  "boot:A",
			Executable:     "/usr/bin/codex",
			CWD:            "/conflict",
			TTY:            "/dev/pts/1",
		},
		{
			PID:            5678,
			PPID:           1,
			ProcessGroupID: 5678,
			StartIdentity:  "boot:B",
			Executable:     "/usr/bin/codex",
			CWD:            "/valid",
			TTY:            "/dev/pts/2",
		},
	}

	watcher := New(Options{
		Store:       store,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(
		context.Background(),
	); !errors.Is(
		err,
		registry.ErrObservationConflict,
	) {
		t.Fatalf("initial cycle error = %v, want observation conflict", err)
	}

	store.enabled = false
	processes = nil
	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	sessions, err := baseStore.List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	for _, session := range sessions {
		if session.Process != nil && session.Process.PID == 5678 {
			t.Fatalf("independent process was not retired after disappearing: %#v", sessions)
		}
	}
}

func TestObserverRetriesConflictingAbsenceWithoutAdvancingTracker(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	baseStore := registry.NewJournal(path, adapters.Rules{})
	store := &conflictObservationStore{Store: baseStore, conflictPID: 1234}
	at := time.Now().UTC().Add(-time.Minute)
	process := processinfo.Process{
		PID:            1234,
		PPID:           1,
		ProcessGroupID: 1234,
		StartIdentity:  "boot:A",
		Executable:     "/usr/bin/codex",
		CWD:            "/work",
		TTY:            "/dev/pts/1",
	}
	processes := []processinfo.Process{process}

	watcher := New(Options{
		Store:       store,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	processes = nil
	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	store.enabled = true
	at = at.Add(time.Second)

	failed, err := watcher.RunOnce(context.Background())
	if !errors.Is(err, registry.ErrObservationConflict) || failed.Gone != 1 {
		t.Fatalf("conflicting absence cycle = %#v, err=%v", failed, err)
	}

	requireOnlySessionPresence(t, baseStore, registry.PresenceLive)

	store.enabled = false
	at = at.Add(time.Second)

	retried, err := watcher.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if retried.Gone != 1 {
		t.Fatalf("successful absence retry = %#v", retried)
	}

	requireNoSessions(t, baseStore)
}

func TestObserverRejectsConcurrentRunsOnOneInstance(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	release := make(chan struct{})
	watcher := New(Options{
		Store: registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{}),
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			close(entered)
			<-release

			return nil, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	firstDone := make(chan error, 1)

	go func() {
		_, err := watcher.RunOnce(context.Background())
		firstDone <- err
	}()

	<-entered

	if _, err := watcher.RunOnce(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("concurrent RunOnce() error = %v, want ErrAlreadyRunning", err)
	}

	close(release)

	if err := <-firstDone; err != nil {
		t.Fatalf("first RunOnce() error = %v", err)
	}
}

func TestObserverRetriesHealthWriteAfterPersistenceFailure(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	blockedParent := filepath.Join(root, "blocked")
	if err := os.WriteFile(blockedParent, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	storePath := filepath.Join(blockedParent, "state.json")
	at := time.Now().UTC()

	watcher := New(Options{
		Store:       registry.NewJournal(filepath.Join(root, "sessions.json"), adapters.Rules{}),
		StorePath:   storePath,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return nil, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(context.Background()); err == nil {
		t.Fatal("expected health persistence failure")
	}

	if err := os.Remove(blockedParent); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(blockedParent, 0o700); err != nil {
		t.Fatal(err)
	}

	at = at.Add(time.Second)

	if _, err := watcher.RunOnce(context.Background()); err != nil {
		t.Fatalf("health write retry error = %v", err)
	}

	if _, err := os.Stat(HealthPath(storePath)); err != nil {
		t.Fatalf("health file was not retried: %v", err)
	}
}

func TestObserverRestartMarksMissingStoredProcessGone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)
	process := processinfo.Process{
		PID:            1234,
		PPID:           1,
		ProcessGroupID: 1234,
		StartIdentity:  "boot:A",
		Executable:     "/usr/bin/codex",
		CWD:            "/work",
		TTY:            "/dev/pts/1",
	}
	processes := []processinfo.Process{process}

	options := Options{
		StorePath: path,
		Now:       func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return processes, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	}
	if _, err := New(options).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	processes = nil
	at = at.Add(time.Second)

	result, err := New(options).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if result.Gone != 1 {
		t.Fatalf("restart result gone = %d, want 1: %#v", result.Gone, result)
	}

	sessions, err := registry.NewJournal(path, adapters.Rules{}).
		List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 0 {
		t.Fatalf("sessions after restart = %#v, want gone process-only session removed", sessions)
	}
}

func seedHookCreatedLiveSession(
	t *testing.T,
	path string,
	at time.Time,
	process processinfo.Process,
) {
	t.Helper()

	activity := registry.ActivityRunning
	presence := registry.PresenceLive

	_, err := registry.NewJournal(path, adapters.Rules{}).
		Observe(context.Background(), registry.Observation{Harness: registry.Harness(
			"omp",
		), At: at, Subject: registry.ObservationIdentity{
			SessionID: "hook-only",
		}, Evidence: &registry.Report{
			Event:    "agent_start",
			Claim:    &presence,
			Activity: &activity,
			Process: &registry.ProcessIdentity{
				PID: process.PID,

				StartIdentity: process.StartIdentity,
			},
			Location: &registry.Location{
				Kind:        registry.MultiplexerTmux,
				SessionName: "0",
				PaneID:      "%1",
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestObserverMarksHookCreatedDeadProcessGoneInOneCycle(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)
	seedHookCreatedLiveSession(t, path, at, processinfo.Process{PID: 4321, StartIdentity: "boot:Z"})

	options := Options{
		StorePath: path,
		Now:       func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return nil, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	}

	result, err := New(options).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if result.Gone != 1 {
		t.Fatalf("result gone = %d, want 1: %#v", result.Gone, result)
	}

	sessions, err := registry.NewJournal(path, adapters.Rules{}).
		List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 || sessions[0].Presence() != registry.PresenceGone {
		t.Fatalf("sessions after sweep: %#v", sessions)
	}
}

func TestObserverKeepsHookCreatedLiveProcessAndRetiresReusedPID(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)
	seedHookCreatedLiveSession(t, path, at, processinfo.Process{PID: 4321, StartIdentity: "boot:Z"})

	newOptions := func(now time.Time, processes []processinfo.Process) Options {
		return Options{
			StorePath: path,
			Now:       func() time.Time { return now },
			ProcessList: func(context.Context) ([]processinfo.Process, error) {
				return processes, nil
			},
			PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
			CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
		}
	}

	liveProcesses := []processinfo.Process{
		{PID: 4321, StartIdentity: "boot:Z", Executable: "/usr/bin/omp"},
	}
	if _, err := New(newOptions(at, liveProcesses)).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	sessions, err := registry.NewJournal(path, adapters.Rules{}).
		List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 || sessions[0].Presence() != registry.PresenceLive {
		t.Fatalf("matching live process must stay live: %#v", sessions)
	}

	reusedProcesses := []processinfo.Process{
		{PID: 4321, StartIdentity: "boot:NEW", Executable: "/usr/bin/omp"},
	}

	result, err := New(
		newOptions(at.Add(time.Second), reusedProcesses),
	).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if result.Gone != 1 {
		t.Fatalf("reused pid result gone = %d, want 1: %#v", result.Gone, result)
	}
}

func TestObserverMarksHookCreatedSessionWithDeadPanePIDGone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)
	activity := registry.ActivityRunning
	presence := registry.PresenceLive

	_, err := registry.NewJournal(path, adapters.Rules{}).
		Observe(context.Background(), registry.Observation{
			Harness: registry.Harness(
				"pi",
			),
			At: at,
			Subject: registry.ObservationIdentity{
				SessionID: "hook-pi-pane",
			},
			Evidence: &registry.Report{
				Event:    "agent_start",
				Claim:    &presence,
				Activity: &activity,
				Location: &registry.Location{
					Kind:        registry.MultiplexerTmux,
					SessionName: "0",
					PaneID:      "%1",
					PanePID:     1392,
				},
			},
		})
	if err != nil {
		t.Fatal(err)
	}

	options := Options{
		StorePath: path,
		Now:       func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			// Process 1392 has died, only unrelated process exists
			return []processinfo.Process{{PID: 99999, StartIdentity: "boot:99999"}}, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	}

	result, err := New(options).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if result.Gone != 1 {
		t.Fatalf("result gone = %d, want 1: %#v", result.Gone, result)
	}

	sessions, err := registry.NewJournal(path, adapters.Rules{}).
		List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 || sessions[0].Presence() != registry.PresenceGone {
		t.Fatalf("sessions after dead pane PID sweep: %#v", sessions)
	}
}

func TestObserverRetiresStaleSessionWithPreviousProcessObservation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.json")
	at := time.Now().UTC().Add(-time.Minute)

	store := registry.NewJournal(path, adapters.Rules{})
	seedStaleSessionHistory(t, store, at)

	preSessions, err := store.List(context.Background(), registry.Filter{})
	if err != nil || len(preSessions) != 1 || preSessions[0].Presence() != registry.PresenceLive ||
		preSessions[0].Observations.Process == nil {
		t.Fatalf("precondition failed: sessions=%#v, error=%v", preSessions, err)
	}

	at = at.Add(10 * time.Second)
	options := Options{
		StorePath: path,
		Now:       func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return nil, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	}

	result, err := New(options).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if result.Gone != 1 {
		t.Fatalf("result gone = %d, want 1: %#v", result.Gone, result)
	}

	sessions, err := store.List(context.Background(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 || sessions[0].Presence() != registry.PresenceGone ||
		sessions[0].Activity() != nil {
		t.Fatalf("session was not retired: %#v", sessions)
	}
}

func seedStaleSessionHistory(t *testing.T, store registry.Store, at time.Time) {
	t.Helper()

	activity := registry.ActivityInterrupted
	presence := registry.PresenceLive
	present := false
	process := processinfo.Process{PID: 2527379, StartIdentity: "boot:dead"}

	start := registry.NativeLifecycleStart

	_, err := store.Observe(
		context.Background(),
		registry.Observation{
			Harness: registry.Harness("omp"),
			At:      at,
			Subject: registry.ObservationIdentity{SessionID: "stale-session"},
			Evidence: &registry.Report{
				Event:     "agent_start",
				Lifecycle: &start,
				Claim:     &presence,
				Activity:  &activity,
				Process: &registry.ProcessIdentity{
					PID:           process.PID,
					StartIdentity: process.StartIdentity,
				},
				Location: &registry.Location{
					Kind:        registry.MultiplexerTmux,
					SessionName: "0",
					PaneID:      "%53",
				},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness: registry.Harness("omp"),
			At:      at.Add(time.Second),
			Subject: registry.ObservationIdentity{SessionID: "stale-session"},
			Evidence: &registry.Sighting{Process: registry.ProcessIdentity{
				PID:           process.PID,
				StartIdentity: process.StartIdentity,
			}, Present: present},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness: registry.Harness("omp"),
			At:      at.Add(2 * time.Second),
			Subject: registry.ObservationIdentity{SessionID: "stale-session"},
			Evidence: &registry.Report{
				Event:     "agent_start",
				Lifecycle: &start,
				Claim:     &presence,
				Activity:  &activity,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Process evidence belongs to the restarted incarnation.
	_, err = store.Observe(context.Background(), registry.Observation{
		Harness: registry.Harness("omp"),
		At:      at.Add(2500 * time.Millisecond),
		Subject: registry.ObservationIdentity{SessionID: "stale-session"},
		Evidence: &registry.Sighting{
			Process: registry.ProcessIdentity{
				PID:           process.PID,
				StartIdentity: process.StartIdentity,
			},
			Present: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("omp"),
			At:       at.Add(3 * time.Second),
			Subject:  registry.ObservationIdentity{SessionID: "stale-session"},
			Evidence: &registry.Report{Event: "agent_end", Activity: &activity},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunWithResultsStreamsEveryCycle(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	results := make([]Result, 0, 1)

	watcher := New(Options{
		Store: registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{}),
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			cancel()
			return nil, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if err := watcher.RunWithResults(ctx, func(result Result) error {
		results = append(results, result)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if len(results) != 1 {
		t.Fatalf("result count = %d, want 1", len(results))
	}
}

func TestObserverSlowsUnchangedPollingAndResumesAfterReports(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store, err := registry.OpenMemoryStore(
			filepath.Join(t.TempDir(), "state.json"),
			adapters.Rules{},
		)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = store.Close() })

		base := 300 * time.Millisecond
		watcher := New(Options{
			Store:       store,
			Interval:    base,
			ProcessList: func(context.Context) ([]processinfo.Process, error) { return nil, nil },
			PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
			CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
			Quiet:       true,
		})
		ctx, cancel := context.WithCancel(t.Context())
		cycles := make(chan Result)

		done := make(chan error, 1)
		go func() {
			done <- watcher.RunWithResults(ctx, func(result Result) error {
				select {
				case cycles <- result:
				case <-ctx.Done():
				}

				return nil
			})
		}()

		t.Cleanup(func() {
			cancel()

			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		first := <-cycles

		second := <-cycles
		if second.ObservedAt.Sub(first.ObservedAt) != base {
			t.Fatalf(
				"initial poll spacing = %s, want configured %s",
				second.ObservedAt.Sub(first.ObservedAt),
				base,
			)
		}

		synctest.Wait()
		time.Sleep(2 * base)
		synctest.Wait()

		select {
		case result := <-cycles:
			t.Fatalf(
				"unchanged inventory was polled again at %s",
				result.ObservedAt.Sub(second.ObservedAt),
			)
		default:
		}

		presence := registry.PresenceLive
		activity := registry.ActivityIdle
		start := registry.NativeLifecycleStart

		_, err = store.Observe(ctx, registry.Observation{
			Harness: registry.Harness("codex"),
			At:      time.Now(),
			Subject: registry.ObservationIdentity{SessionID: "sample"},
			Evidence: &registry.Report{
				Event:     "session_start",
				Lifecycle: &start,
				Claim:     &presence,
				Activity:  &activity,
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		changed := <-cycles

		resumed := <-cycles
		if resumed.ObservedAt.Sub(changed.ObservedAt) != base {
			t.Fatalf(
				"poll spacing after a native report = %s, want configured %s",
				resumed.ObservedAt.Sub(changed.ObservedAt),
				base,
			)
		}
	})
}

func TestObserverIdlePollingHonorsLongerConfiguredInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store, err := registry.OpenMemoryStore(
			filepath.Join(t.TempDir(), "state.json"),
			adapters.Rules{},
		)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = store.Close() })

		base := 4 * idleObserverInterval
		watcher := New(Options{
			Store:       store,
			Interval:    base,
			ProcessList: func(context.Context) ([]processinfo.Process, error) { return nil, nil },
			PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
			CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
			Quiet:       true,
		})
		ctx, cancel := context.WithCancel(t.Context())
		cycles := make(chan Result)

		done := make(chan error, 1)
		go func() {
			done <- watcher.RunWithResults(ctx, func(result Result) error {
				select {
				case cycles <- result:
				case <-ctx.Done():
				}

				return nil
			})
		}()

		t.Cleanup(func() {
			cancel()

			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		first := <-cycles

		second := <-cycles
		if second.ObservedAt.Sub(first.ObservedAt) != base {
			t.Fatalf(
				"initial poll spacing = %s, want configured %s",
				second.ObservedAt.Sub(first.ObservedAt),
				base,
			)
		}

		synctest.Wait()
		time.Sleep(base / 2)
		synctest.Wait()

		select {
		case result := <-cycles:
			t.Fatalf(
				"idle policy accelerated configured polling to %s",
				result.ObservedAt.Sub(second.ObservedAt),
			)
		default:
		}
	})
}

func TestObserverKeepsConfiguredPollingAfterDiscoveryFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store, err := registry.OpenMemoryStore(
			filepath.Join(t.TempDir(), "state.json"),
			adapters.Rules{},
		)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = store.Close() })

		base := 300 * time.Millisecond
		watcher := New(Options{
			Store:       store,
			Interval:    base,
			ProcessList: func(context.Context) ([]processinfo.Process, error) { return nil, os.ErrPermission },
			PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
			CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
			Quiet:       true,
		})
		ctx, cancel := context.WithCancel(t.Context())
		cycles := make(chan Result)

		done := make(chan error, 1)
		go func() {
			done <- watcher.RunWithResults(ctx, func(result Result) error {
				select {
				case cycles <- result:
				case <-ctx.Done():
				}

				return nil
			})
		}()

		t.Cleanup(func() {
			cancel()

			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		<-cycles
		second := <-cycles

		third := <-cycles
		if third.ObservedAt.Sub(second.ObservedAt) != base {
			t.Fatalf(
				"poll spacing after failed discovery = %s, want configured %s",
				third.ObservedAt.Sub(second.ObservedAt),
				base,
			)
		}
	})
}

func TestObserverKeepsPollingWhileMissingProcessAwaitsRetirement(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	at := time.Now().UTC().Add(-time.Minute)
	processes := []processinfo.Process{{
		PID: 1234, PPID: 1, ProcessGroupID: 1234, StartIdentity: "boot:A",
		Executable: "/usr/bin/codex", CWD: "/work", TTY: "/dev/pts/1",
	}}
	watcher := New(Options{
		Store:       store,
		Interval:    time.Second,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	schedule := pollSchedule{source: unchangedRevision{}, revision: 0, known: false}

	cycle := func() time.Duration {
		t.Helper()

		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		at = at.Add(time.Second)

		return watcher.nextInterval(&schedule, nil)
	}

	cycle()

	if got := cycle(); got != idleObserverInterval {
		t.Fatalf("interval with a steady process = %s, want idle %s", got, idleObserverInterval)
	}

	processes = nil

	if got := cycle(); got != time.Second {
		t.Fatalf("interval while a process awaits retirement = %s, want 1s", got)
	}

	if got := cycle(); got != idleObserverInterval {
		t.Fatalf("interval after retirement = %s, want idle %s", got, idleObserverInterval)
	}

	requireNoSessions(t, store)
}

func TestObserverKeepsPollingWhileScreenDecidesActivity(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	process, pane := detectionProcessPane(140, "codex")
	options := detectionObserverOptions(store, process, pane, t.TempDir())
	options.Interval = time.Second
	options.ScreenCapture = func(context.Context, mux.Pane) (mux.ScreenSnapshot, error) {
		return mux.ScreenSnapshot{Text: "› next task\nContext 63% used", Title: "codex"}, nil
	}
	watcher := New(options)
	schedule := pollSchedule{source: unchangedRevision{}, revision: 0, known: false}

	for range 3 {
		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := watcher.nextInterval(&schedule, nil); got != time.Second {
			t.Fatalf("interval while screen decides activity = %s, want 1s", got)
		}
	}

	idle := New(Options{
		Store:        store,
		Interval:     time.Second,
		IdleInterval: 5 * time.Second,
		ProcessList:  func(context.Context) ([]processinfo.Process, error) { return nil, nil },
		PaneList:     func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList:  func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	idleSchedule := pollSchedule{source: unchangedRevision{}, revision: 1, known: true}

	if got := idle.nextInterval(&idleSchedule, nil); got != 5*time.Second {
		t.Fatalf("interval without polled state = %s, want configured idle 5s", got)
	}
}

func TestObserverBacksOffSteadyScreenPollingAndSnapsBackOnChange(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	process, pane := detectionProcessPane(141, "codex")
	options := detectionObserverOptions(store, process, pane, t.TempDir())
	options.Interval = time.Second

	screenText := "› next task\nContext 63% used"
	options.ScreenCapture = func(context.Context, mux.Pane) (mux.ScreenSnapshot, error) {
		return mux.ScreenSnapshot{Text: screenText, Title: "codex"}, nil
	}
	watcher := New(options)
	schedule := pollSchedule{source: unchangedRevision{}, revision: 0, known: false}

	want := []time.Duration{
		time.Second,
		time.Second,
		time.Second,
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		10 * time.Second,
		10 * time.Second,
	}
	for i, wantInterval := range want {
		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := watcher.nextInterval(&schedule, nil); got != wantInterval {
			t.Fatalf("cycle %d interval = %s, want %s", i+1, got, wantInterval)
		}
	}

	screenText = "Working on task..."

	if _, err := watcher.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := watcher.nextInterval(&schedule, nil); got != time.Second {
		t.Fatalf("interval after screen change = %s, want 1s", got)
	}

	huge := New(Options{
		Store:        store,
		Interval:     time.Duration(1<<62 - 1),
		IdleInterval: time.Duration(1<<62 - 1),
	})
	huge.scheduler.screenPolled = true
	huge.scheduler.screenStableCycles = 10

	if got := huge.scheduler.screenPollInterval(); got != time.Duration(1<<62-1) {
		t.Fatalf("huge interval overflowed: got %s", got)
	}
}

func TestObserverBacksOffSteadyPermissionDetailWithMemoryStore(t *testing.T) {
	t.Parallel()

	store, err := registry.OpenMemoryStore(
		filepath.Join(t.TempDir(), "sessions.json"),
		adapters.Rules{},
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	process, pane := detectionProcessPane(142, "codex")
	at := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)

	var (
		processes = []processinfo.Process{process}
		panes     = []mux.Pane{pane}
		paneErr   error
	)

	options := detectionObserverOptions(store, process, pane, t.TempDir())
	options.Interval = time.Second
	options.ProcessConfirmation = -1
	options.Now = func() time.Time { return at }
	options.ProcessList = func(context.Context) ([]processinfo.Process, error) { return processes, nil }
	options.PaneList = func(context.Context) ([]mux.Pane, error) { return panes, paneErr }
	options.ScreenCapture = func(context.Context, mux.Pane) (mux.ScreenSnapshot, error) {
		return mux.ScreenSnapshot{
			Text:  "Would you like to run the following command?\n1. Yes\n2. No",
			Title: "codex",
		}, nil
	}

	watcher := New(options)
	schedule := pollSchedule{source: store, revision: 0, known: false}

	cycle := func() time.Duration {
		t.Helper()

		at = at.Add(time.Second)

		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		return watcher.nextInterval(&schedule, nil)
	}

	// Prime initial observation, then verify backoff even while Detail.ObservedAt bumps MemoryStore.Revision.
	cycle()

	revBeforeSteady := store.Revision()

	var lastInterval time.Duration
	for range 8 {
		lastInterval = cycle()
	}

	if store.Revision() <= revBeforeSteady {
		t.Fatalf(
			"expected steady permission detail heartbeats to advance revision beyond %d",
			revBeforeSteady,
		)
	}

	if lastInterval != 10*time.Second {
		t.Fatalf("steady permission detail interval = %s, want 10s", lastInterval)
	}

	// Degraded pane scan must not trigger 20s idle sleep even if no polled panes were returned.
	panes = nil
	paneErr = errObserverCycleDegraded

	if got := cycle(); got != time.Second {
		t.Fatalf("degraded pane scan interval = %s, want 1s", got)
	}

	// Recover to steady backoff, then verify external store report snaps back to 1s.
	panes = []mux.Pane{pane}
	paneErr = nil

	for range 8 {
		lastInterval = cycle()
	}

	if lastInterval != 10*time.Second {
		t.Fatalf("recovered steady interval = %s, want 10s", lastInterval)
	}

	at = at.Add(time.Second)

	running := registry.ActivityRunning
	if _, err := store.Observe(t.Context(), registry.Observation{
		Harness: registry.Harness("codex"),
		At:      at,
		Subject: registry.ObservationIdentity{SessionID: "external-session"},
		Evidence: &registry.Report{
			Event:    "turn_started",
			Activity: &running,
		},
	}); err != nil {
		t.Fatal(err)
	}

	if got := cycle(); got != time.Second {
		t.Fatalf("interval after external report = %s, want 1s", got)
	}

	// Removing the last polled pane on a clean scan eventually enters the 20s idle interval.
	processes = nil
	panes = nil

	cycle()

	if got := cycle(); got != time.Second {
		t.Fatalf("interval during retirement = %s, want 1s", got)
	}

	if got := cycle(); got != 20*time.Second {
		t.Fatalf("interval after last polled pane disappears = %s, want 20s", got)
	}
}

type concurrentReportStore struct {
	*registry.MemoryStore

	onObserveBatch func()
}

func (s *concurrentReportStore) ObserveBatch(
	ctx context.Context,
	observations []registry.Observation,
) ([]registry.Session, error) {
	sessions, err := s.MemoryStore.ObserveBatch(ctx, observations)
	if err == nil && s.onObserveBatch != nil {
		hook := s.onObserveBatch
		s.onObserveBatch = nil

		hook()
	}

	return sessions, err
}

func TestObserverDoesNotMistakeConcurrentExternalReportForSelfHeartbeat(t *testing.T) {
	t.Parallel()

	baseStore, err := registry.OpenMemoryStore(
		filepath.Join(t.TempDir(), "sessions.json"),
		adapters.Rules{},
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = baseStore.Close() })

	store := &concurrentReportStore{MemoryStore: baseStore, onObserveBatch: nil}
	process, pane := detectionProcessPane(143, "codex")
	at := time.Date(2026, 12, 7, 1, 10, 0, 0, time.UTC)

	options := detectionObserverOptions(store, process, pane, t.TempDir())
	options.Interval = time.Second
	options.ProcessConfirmation = -1
	options.Now = func() time.Time { return at }
	options.ScreenCapture = func(context.Context, mux.Pane) (mux.ScreenSnapshot, error) {
		return mux.ScreenSnapshot{Text: "› next task\nContext 63% used", Title: "codex"}, nil
	}

	watcher := New(options)
	schedule := pollSchedule{source: store, revision: 0, known: false}

	cycle := func() time.Duration {
		t.Helper()

		at = at.Add(time.Second)

		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		return watcher.nextInterval(&schedule, nil)
	}

	cycle()

	var steady time.Duration
	for range 8 {
		steady = cycle()
	}

	if steady != 10*time.Second {
		t.Fatalf("steady non-detail interval = %s, want 10s", steady)
	}

	revBeforeInject := store.Revision()

	// Inject an unrelated external report during ObserveBatch while the observer's own
	// batch makes no detail heartbeat; Revision advances by +1 and must snap back to 1s.
	store.onObserveBatch = func() {
		running := registry.ActivityRunning
		if _, observeErr := baseStore.Observe(t.Context(), registry.Observation{
			Harness: registry.Harness("codex"),
			At:      at,
			Subject: registry.ObservationIdentity{SessionID: "concurrent-external"},
			Evidence: &registry.Report{
				Event:    "turn_started",
				Activity: &running,
			},
		}); observeErr != nil {
			t.Errorf("inject external report: %v", observeErr)
		}
	}

	if got := cycle(); got != time.Second {
		t.Fatalf("interval after concurrent external report = %s, want 1s", got)
	}

	if got := store.Revision(); got != revBeforeInject+1 {
		t.Fatalf("revision after injected report = %d, want %d", got, revBeforeInject+1)
	}
}

func TestObserverConflictRecoveryCommitsRecordedRetirements(t *testing.T) {
	t.Parallel()

	baseStore := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	store := &conflictObservationStore{Store: baseStore, conflictPID: 1234}
	at := time.Now().UTC().Add(-time.Minute)
	conflicting := processinfo.Process{
		PID: 1234, PPID: 1, ProcessGroupID: 1234, StartIdentity: "boot:A",
		Executable: "/usr/bin/codex", CWD: "/conflict", TTY: "/dev/pts/1",
	}
	retiring := processinfo.Process{
		PID: 5678, PPID: 1, ProcessGroupID: 5678, StartIdentity: "boot:B",
		Executable: "/usr/bin/codex", CWD: "/retiring", TTY: "/dev/pts/2",
	}
	fresh := processinfo.Process{
		PID: 9012, PPID: 1, ProcessGroupID: 9012, StartIdentity: "boot:C",
		Executable: "/usr/bin/codex", CWD: "/fresh", TTY: "/dev/pts/3",
	}
	processes := []processinfo.Process{conflicting, retiring}
	watcher := New(Options{
		Store:       store,
		Now:         func() time.Time { return at },
		ProcessList: func(context.Context) ([]processinfo.Process, error) { return processes, nil },
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})

	for _, next := range [][]processinfo.Process{{conflicting}, {conflicting, fresh}} {
		if _, err := watcher.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}

		processes = next
		at = at.Add(time.Second)
	}

	store.enabled = true
	watcher.continuous = true

	if _, err := watcher.RunOnce(t.Context()); !errors.Is(err, registry.ErrObservationConflict) {
		t.Fatalf("conflicting cycle error = %v, want observation conflict", err)
	}

	retiredKey := processKey{harness: registry.Harness("codex"), pid: 5678, start: "boot:B"}
	if _, tracked := watcher.tracked[retiredKey]; tracked {
		t.Fatalf("recorded retirement still tracked: %#v", watcher.tracked)
	}

	freshKey := processKey{harness: registry.Harness("codex"), pid: 9012, start: "boot:C"}
	if _, held := watcher.candidates[freshKey]; !held {
		t.Fatalf(
			"candidates after conflict = %#v, want the unconfirmed process",
			watcher.candidates,
		)
	}

	sessions, err := baseStore.List(t.Context(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	for _, session := range sessions {
		if session.Process != nil && session.Process.PID == 5678 &&
			session.Presence() == registry.PresenceLive {
			t.Fatalf("retired process session stayed live: %#v", session)
		}
	}
}

func TestObserverTracksReportedInnerAgentOfSameHarness(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), adapters.Rules{})
	outer := processinfo.Process{
		PID: 20, PPID: 1, ProcessGroupID: 20, StartIdentity: "boot:20",
		Executable: "/usr/bin/claude", CWD: "/work", TTY: "/dev/pts/4",
	}
	shell := processinfo.Process{
		PID: 21, PPID: 20, ProcessGroupID: 21, StartIdentity: "boot:21",
		Executable: "/usr/bin/bash", CWD: "/work", TTY: "/dev/pts/4",
	}
	inner := processinfo.Process{
		PID: 22, PPID: 21, ProcessGroupID: 22, StartIdentity: "boot:22",
		Executable: "/usr/bin/claude", CWD: "/work/inner", TTY: "/dev/pts/4",
	}
	presence := registry.PresenceLive
	start := registry.NativeLifecycleStart

	if _, err := store.Observe(t.Context(), registry.Observation{
		Harness: registry.Harness("claude"),
		At:      time.Now().UTC(),
		Subject: registry.ObservationIdentity{SessionID: "inner-session"},
		Evidence: &registry.Report{
			Event:     "session_start",
			Lifecycle: &start,
			Claim:     &presence,
			Process:   observerProcessIdentity(inner),
		},
	}); err != nil {
		t.Fatal(err)
	}

	watcher := New(Options{
		Store: store,
		ProcessList: func(context.Context) ([]processinfo.Process, error) {
			return []processinfo.Process{outer, shell, inner}, nil
		},
		PaneList:    func(context.Context) ([]mux.Pane, error) { return nil, nil },
		CatalogList: func(context.Context) ([]CatalogEntry, error) { return nil, nil },
	})
	if _, err := watcher.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	innerKey := processKey{harness: registry.Harness("claude"), pid: 22, start: "boot:22"}
	if _, tracked := watcher.tracked[innerKey]; !tracked {
		t.Fatalf("tracked processes = %#v, want the reported inner agent", watcher.tracked)
	}

	sessions, err := store.List(t.Context(), registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	for _, session := range sessions {
		if session.SessionID != "inner-session" {
			continue
		}

		sighting := session.Observations.Process
		if sighting == nil || !sighting.Sighting.Present || sighting.Sighting.Process.PID != 22 {
			t.Fatalf("inner session process observation = %#v, want a sighting of PID 22", sighting)
		}

		return
	}

	t.Fatalf("sessions = %#v, want the reported inner session", sessions)
}

type unchangedRevision struct{}

func (unchangedRevision) Revision() uint64 { return 1 }
