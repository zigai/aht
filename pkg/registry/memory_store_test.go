package registry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errInjectedSync = errors.New("injected sync failure")

type syncGateFS struct {
	osRegistryFS

	armed   atomic.Bool
	entered chan string
	release chan error

	statArmed   atomic.Bool
	statEntered chan string
	statRelease chan struct{}
}

type syncGateFile struct {
	registryFile

	gate *syncGateFS
}

func TestMemoryStoreNativePresenceIsolation(t *testing.T) {
	t.Parallel()

	for _, operation := range []string{"observe", "batch", "get", "state", "reducer"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()

			store, err := OpenMemoryStore(filepath.Join(t.TempDir(), "state.json"), fixtureRules{})
			if err != nil {
				t.Fatal(err)
			}

			at := time.Now().UTC()
			observation := Observation{
				Harness: harnessAlternate, At: at,
				Subject:  ObservationIdentity{SessionID: "session"},
				Evidence: &Report{Event: "session_start", Claim: new(PresenceLive)},
			}

			session, err := store.Observe(t.Context(), observation)
			if err != nil {
				t.Fatal(err)
			}

			input := State{Sessions: map[string]Session{session.ID: session}, UpdatedAt: at}

			switch operation {
			case "observe":
			case "batch":
				var sessions []Session

				sessions, err = store.ObserveBatch(t.Context(), []Observation{observation})
				if err == nil {
					session = sessions[0]
				}
			case "get":
				session, err = store.Get(t.Context(), session.ID)
			case "state":
				var state StateSnapshot

				state, err = store.State(t.Context(), Filter{})
				if err == nil {
					session = state.Sessions[0]
				}
			case "reducer":
				var state State

				state, _, err = NewReducer(fixtureRules{}).Apply(input, nil, at)
				if err == nil {
					session = state.Sessions[session.ID]
				}
			}

			if err != nil {
				t.Fatal(err)
			}

			*session.Observations.Native.Presence = PresenceGone

			stored, err := store.Get(t.Context(), session.ID)
			if err != nil {
				t.Fatal(err)
			}

			if *stored.Observations.Native.Presence != PresenceLive {
				t.Fatal("mutating returned native presence changed stored evidence")
			}

			if operation == "reducer" &&
				*input.Sessions[session.ID].Observations.Native.Presence != PresenceLive {
				t.Fatal("mutating reducer output changed input evidence")
			}
		})
	}
}

func TestMemoryStorePublishesOnlyEffectiveStateChanges(t *testing.T) {
	t.Parallel()

	store, err := OpenMemoryStore(filepath.Join(t.TempDir(), "state.json"), fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

	store.setNowForTest(func() time.Time { return base })

	initial, err := store.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if initial.Revision != 1 || len(initial.Sessions) != 0 {
		t.Fatalf("initial state = %#v, want empty revision 1", initial)
	}

	running := ActivityRunning

	observation := Observation{
		Harness: harnessAlternate,
		At:      base,
		Subject: ObservationIdentity{SessionID: "live"},
		Evidence: &Report{
			Reporter: Reporter{Integration: "alternate-extension"},
			Event:    "agent_start",
			Activity: &running,
		},
	}
	if _, err := store.Observe(t.Context(), observation); err != nil {
		t.Fatal(err)
	}

	changed, err := store.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if changed.Revision != 2 || len(changed.Sessions) != 1 {
		t.Fatalf("changed state = %#v, want one session at revision 2", changed)
	}

	observation.At = base.Add(time.Second)
	if _, err := store.Observe(t.Context(), observation); err != nil {
		t.Fatal(err)
	}

	heartbeat, err := store.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if heartbeat.Revision != changed.Revision {
		t.Fatalf("heartbeat revision = %d, want unchanged %d", heartbeat.Revision, changed.Revision)
	}

	idle := ActivityIdle
	observation.SetActivity(&idle)
	observation.Report().Event = "agent_end"

	observation.At = base.Add(2 * time.Second)
	if _, err := store.Observe(t.Context(), observation); err != nil {
		t.Fatal(err)
	}

	settled, err := store.WaitForRevision(t.Context(), changed.Revision, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if settled.Revision != 3 || settled.Sessions[0].Activity() == nil ||
		*settled.Sessions[0].Activity() != ActivityIdle {
		t.Fatalf("settled state = %#v, want idle revision 3", settled)
	}
}

func TestSequencedNativeReportsRejectStaleAndUnsequencedUpdates(t *testing.T) {
	t.Parallel()

	store, err := OpenMemoryStore(filepath.Join(t.TempDir(), "state.json"), fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

	store.setNowForTest(func() time.Time { return base.Add(time.Minute) })

	reporter := Reporter{Integration: "alternate-extension"}
	running := ActivityRunning
	sequence := uint64(20)
	reporter.Sequence = &sequence

	observation := Observation{
		Harness:  harnessAlternate,
		At:       base.Add(10 * time.Second),
		Subject:  ObservationIdentity{SessionID: "sequenced"},
		Evidence: &Report{Reporter: reporter, Event: "agent_start", Activity: &running},
	}
	if _, err := store.Observe(t.Context(), observation); err != nil {
		t.Fatal(err)
	}

	idle := ActivityIdle
	staleSequence := uint64(19)

	observation.SetActivity(&idle)
	observation.Report().Reporter.Sequence = &staleSequence

	observation.At = base.Add(20 * time.Second)
	if _, err := store.Observe(t.Context(), observation); !errors.Is(err, ErrObservationConflict) {
		t.Fatalf("stale sequence error = %v, want observation conflict", err)
	}

	observation.Report().Reporter.Sequence = nil

	observation.At = base.Add(30 * time.Second)
	if _, err := store.Observe(t.Context(), observation); !errors.Is(err, ErrObservationConflict) {
		t.Fatalf("unsequenced report error = %v, want observation conflict", err)
	}

	newSequence := uint64(21)
	observation.Report().Reporter.Sequence = &newSequence
	observation.At = base

	session, err := store.Observe(context.Background(), observation)
	if err != nil {
		t.Fatal(err)
	}

	if session.Activity() == nil || *session.Activity() != ActivityIdle {
		t.Fatalf("sequenced clock-regressed session = %#v, want idle", session)
	}

	if session.Observations.Native == nil || session.Observations.Native.Reporter.Sequence == nil ||
		*session.Observations.Native.Reporter.Sequence != newSequence {
		t.Fatalf("native sequence = %#v, want %d", session.Observations.Native, newSequence)
	}
}

func BenchmarkRegistryObserveWith65Sessions(b *testing.B) {
	b.Run("file", func(b *testing.B) {
		benchmarkRegistryObserve(
			b,
			NewJournal(filepath.Join(b.TempDir(), "state.json"), fixtureRules{}),
		)
	})
	b.Run("memory", func(b *testing.B) {
		store, err := OpenMemoryStore(filepath.Join(b.TempDir(), "state.json"), fixtureRules{})
		if err != nil {
			b.Fatal(err)
		}

		benchmarkRegistryObserve(b, store)
	})
}

func benchmarkRegistryObserve(b *testing.B, store Store) {
	b.Helper()

	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	idle := ActivityIdle

	seed := make([]Observation, 65)
	for index := range seed {
		seed[index] = Observation{
			Harness: harnessAlternate,
			At:      base.Add(time.Duration(index) * time.Nanosecond),
			Subject: ObservationIdentity{SessionID: "session-" + strconv.Itoa(index)},
			Evidence: &Report{
				Reporter: Reporter{Integration: "alternate-extension"},
				Event:    "session_start",
				Activity: &idle,
			},
		}
	}

	if _, err := store.ObserveBatch(b.Context(), seed); err != nil {
		b.Fatal(err)
	}

	running := ActivityRunning
	observation := seed[0]
	observation.SetActivity(&running)
	observation.Report().Event = "agent_start"
	observation.At = base.Add(time.Second)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		observation.At = observation.At.Add(time.Nanosecond)
		if _, err := store.Observe(b.Context(), observation); err != nil {
			b.Fatal(err)
		}
	}
}

func TestMemoryStoreResetClearsLiveState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")

	s, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)

	s.setNowForTest(func() time.Time { return now })

	saved, err := s.Observe(
		ctx,
		Observation{
			Harness: harnessSecondary,
			At:      now,
			Subject: ObservationIdentity{SessionID: "reset-me"},
			Evidence: &Report{
				Event:    "agent_start",
				Claim:    new(PresenceLive),
				Activity: new(ActivityRunning),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if err = s.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	disk := NewJournal(path, fixtureRules{})
	if _, err = disk.Reset(ctx); err != nil {
		t.Fatal(err)
	}

	live, err := s.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Second)
	if _, err = s.Observe(
		ctx,
		Observation{
			Harness: harnessSecondary,
			At:      now,
			Subject: ObservationIdentity{SessionID: "unrelated"},
			Evidence: &Report{
				Event:    "agent_start",
				Claim:    new(PresenceLive),
				Activity: new(ActivityRunning),
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	if err = s.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	_, restoredErr := disk.Get(ctx, saved.ID)
	if len(live) != 0 || restoredErr == nil {
		t.Fatalf(
			"reset left %d live records; deleted record restored on flush=%v",
			len(live),
			restoredErr == nil,
		)
	}
}

func TestResetCountsJournaledSessions(t *testing.T) {
	t.Parallel()

	for _, resetter := range []string{"owner", "journal"} {
		t.Run(resetter, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.json")

			owner, err := OpenMemoryStore(path, fixtureRules{})
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = owner.Close() })

			if _, err := owner.Observe(t.Context(), liveReport("checkpointed")); err != nil {
				t.Fatal(err)
			}

			if err := owner.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}

			// A fallback writer appends to the journal while the owner runs.
			external := NewJournal(path, fixtureRules{})
			if _, err := external.Observe(t.Context(), liveReport("journaled")); err != nil {
				t.Fatal(err)
			}

			var result ResetResult
			if resetter == "owner" {
				result, err = owner.Reset(t.Context())
			} else {
				result, err = external.Reset(t.Context())
			}

			if err != nil {
				t.Fatal(err)
			}

			if result.Cleared != 2 {
				t.Fatalf("Reset cleared %d sessions, want 2", result.Cleared)
			}

			state, err := owner.State(t.Context(), Filter{})
			if err != nil {
				t.Fatal(err)
			}

			if len(state.Sessions) != 0 {
				t.Fatalf("State after reset = %v, want none", nativeSessionIDs(state.Sessions))
			}
		})
	}
}

func TestMemoryStoreFollowsJournalReplacedByReset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")

	s, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	report := func(sessionID string) Observation {
		return Observation{
			Harness: harnessSecondary,
			At:      now,
			Subject: ObservationIdentity{SessionID: sessionID},
			Evidence: &Report{
				Event:    "agent_start",
				Claim:    new(PresenceLive),
				Activity: new(ActivityRunning),
			},
		}
	}

	s.setNowForTest(func() time.Time { return now })

	if _, err = s.Observe(ctx, report("before-reset")); err != nil {
		t.Fatal(err)
	}

	disk := NewJournal(path, fixtureRules{})
	disk.setNowForTest(func() time.Time { return now })

	if _, err = disk.Reset(ctx); err != nil {
		t.Fatal(err)
	}

	for _, sessionID := range []string{"after-reset-1", "after-reset-2", "after-reset-3"} {
		if _, err = disk.Observe(ctx, report(sessionID)); err != nil {
			t.Fatal(err)
		}
	}

	live, err := s.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	persisted, err := disk.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := sessionIDs(
		live,
	), sessionIDs(
		persisted,
	); len(want) != 3 ||
		!maps.Equal(got, want) {
		t.Fatalf("owner sessions after reset = %v, journal holds %v", got, want)
	}
}

func TestMemoryStoreFlushPreservesExternalFallbackWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")

	s, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)

	s.setNowForTest(func() time.Time { return now })

	disk := NewJournal(path, fixtureRules{})
	disk.setNowForTest(func() time.Time { return now })

	saved, err := disk.Observe(
		ctx,
		Observation{
			Harness: harnessSecondary,
			At:      now,
			Subject: ObservationIdentity{SessionID: "arrived-before-socket"},
			Evidence: &Report{
				Event:    "agent_start",
				Claim:    new(PresenceLive),
				Activity: new(ActivityRunning),
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.Observe(
		ctx,
		Observation{
			Harness: harnessSecondary,
			At:      now,
			Subject: ObservationIdentity{SessionID: "broker-update"},
			Evidence: &Report{
				Event:    "agent_start",
				Claim:    new(PresenceLive),
				Activity: new(ActivityRunning),
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	if err = s.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err = disk.Get(ctx, saved.ID); errors.Is(err, ErrSessionNotFound) {
		t.Fatal("successful fallback observation overwritten by broker loaded snapshot")
	} else if err != nil {
		t.Fatal(err)
	}
}

func (g *syncGateFS) Open(path string) (registryFile, error) {
	file, err := g.osRegistryFS.Open(path)
	if err != nil {
		return nil, err
	}

	return syncGateFile{registryFile: file, gate: g}, nil
}

func (g *syncGateFS) OpenFile(path string, flag int, mode os.FileMode) (registryFile, error) {
	file, err := g.osRegistryFS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}

	return syncGateFile{registryFile: file, gate: g}, nil
}

func (g *syncGateFS) CreateTemp(dir string, pattern string) (registryFile, error) {
	file, err := g.osRegistryFS.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}

	return syncGateFile{registryFile: file, gate: g}, nil
}

func (f syncGateFile) Sync() error {
	if f.gate.armed.Load() {
		f.gate.entered <- filepath.Base(f.Name())

		if err := <-f.gate.release; err != nil {
			return err
		}
	}

	if err := f.registryFile.Sync(); err != nil {
		return fmt.Errorf("syncing gated file: %w", err)
	}

	return nil
}

func (g *syncGateFS) Lstat(path string) (os.FileInfo, error) {
	if g.statArmed.CompareAndSwap(true, false) {
		g.statEntered <- filepath.Base(path)

		<-g.statRelease
	}

	return g.osRegistryFS.Lstat(path)
}

func openSyncGatedStore(t *testing.T) (*MemoryStore, *syncGateFS) {
	t.Helper()

	dir := t.TempDir()
	gate := &syncGateFS{
		entered:     make(chan string),
		release:     make(chan error),
		statEntered: make(chan string),
		statRelease: make(chan struct{}),
	}

	registryFSByDir.Store(dir, gate)
	t.Cleanup(func() { registryFSByDir.Delete(dir) })

	store, err := OpenMemoryStore(filepath.Join(dir, "state.json"), fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		gate.armed.Store(false)

		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	return store, gate
}

func liveReport(sessionID string) Observation {
	return Observation{
		Harness: harnessSecondary,
		At:      time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC),
		Subject: ObservationIdentity{SessionID: sessionID},
		Evidence: &Report{
			Event:    "agent_start",
			Claim:    new(PresenceLive),
			Activity: new(ActivityRunning),
		},
	}
}

func nativeSessionIDs(sessions []Session) map[string]bool {
	ids := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		ids[session.SessionID] = true
	}

	return ids
}

func requireStateDuringEachSync(
	t *testing.T,
	store *MemoryStore,
	gate *syncGateFS,
	want map[string]bool,
	operation func() error,
) {
	t.Helper()

	gate.armed.Store(true)

	done := make(chan error, 1)

	go func() { done <- operation() }()

	held := 0

	for {
		select {
		case err := <-done:
			gate.armed.Store(false)

			if err != nil {
				t.Fatal(err)
			}

			if held == 0 {
				t.Fatal("operation finished without a sync")
			}

			return
		case name := <-gate.entered:
			held++

			read := make(chan error, 1)

			var state StateSnapshot

			go func() {
				var err error

				state, err = store.State(context.Background(), Filter{})
				read <- err
			}()

			select {
			case err := <-read:
				gate.release <- nil

				if err != nil {
					t.Fatal(err)
				}

				if got := nativeSessionIDs(state.Sessions); !maps.Equal(got, want) {
					t.Fatalf("State during sync of %s = %v, want %v", name, got, want)
				}
			case <-time.After(time.Second):
				gate.armed.Store(false)

				gate.release <- nil

				t.Fatalf(
					"State blocked while sync of %s was held; then returned %v, operation %v",
					name, <-read, <-done,
				)
			}
		}
	}
}

func TestMemoryStoreStateDoesNotWaitForCommandSync(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)

	// A reader during the sync sees only state that is already durable.
	committed := map[string]bool{}

	for _, sessionID := range []string{"first", "second"} {
		requireStateDuringEachSync(t, store, gate, maps.Clone(committed), func() error {
			_, err := store.Observe(t.Context(), liveReport(sessionID))
			return err
		})

		committed[sessionID] = true
	}
}

func requireStateAfterExternalWrite(
	t *testing.T,
	store *MemoryStore,
	gate *syncGateFS,
	operation func(attempt int) (string, error),
) {
	t.Helper()

	external := NewJournal(store.Path(), fixtureRules{})
	want := map[string]bool{}

	var lockArmed atomic.Bool

	locked := make(chan struct{})

	store.setFilesLockedForTest(func() {
		if lockArmed.CompareAndSwap(true, false) {
			locked <- struct{}{}
		}
	})

	for attempt := range 10 {
		externalID := fmt.Sprintf("external-%d", attempt)
		if _, err := external.Observe(t.Context(), liveReport(externalID)); err != nil {
			t.Fatal(err)
		}

		want[externalID] = true

		type stateResult struct {
			state StateSnapshot
			err   error
		}

		read := make(chan stateResult, 1)

		gate.statArmed.Store(true)

		go func() {
			state, err := store.State(context.Background(), Filter{})
			read <- stateResult{state: state, err: err}
		}()

		<-gate.statEntered
		gate.armed.Store(true)

		var operationID string

		done := make(chan error, 1)

		lockArmed.Store(true)

		go func() {
			var err error

			operationID, err = operation(attempt)
			done <- err
		}()

		<-locked

		gate.statRelease <- struct{}{}

		var result stateResult

		select {
		case result = <-read:
		case name := <-gate.entered:
			select {
			case result = <-read:
				gate.armed.Store(false)

				gate.release <- nil
			case <-time.After(time.Second):
				gate.armed.Store(false)

				gate.release <- nil

				late := <-read
				t.Fatalf(
					"State blocked while sync of %s was held; then returned %v, %v",
					name, nativeSessionIDs(late.state.Sessions), late.err,
				)
			}
		}

		gate.armed.Store(false)
		finishGatedOperation(t, gate, done)

		if result.err != nil {
			t.Fatal(result.err)
		}

		// The operation's own change is not durable while the reader runs, so
		// the reader sees the external writes and nothing else.
		if got := nativeSessionIDs(result.state.Sessions); !maps.Equal(got, want) {
			t.Fatalf("State after external write = %v, want %v", got, want)
		}

		if operationID != "" {
			want[operationID] = true
		}
	}
}

func finishGatedOperation(t *testing.T, gate *syncGateFS, done chan error) {
	t.Helper()

	for {
		select {
		case <-gate.entered:
			gate.release <- nil
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}

			return
		}
	}
}

func TestMemoryStoreStateAfterExternalWriteDoesNotWaitForCommandSync(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)

	requireStateAfterExternalWrite(t, store, gate, func(attempt int) (string, error) {
		sessionID := fmt.Sprintf("owner-%d", attempt)
		_, err := store.Observe(t.Context(), liveReport(sessionID))

		return sessionID, err
	})
}

func TestMemoryStoreStateAfterExternalWriteDoesNotWaitForCheckpointSync(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)

	requireStateAfterExternalWrite(t, store, gate, func(int) (string, error) {
		return "", store.Flush(t.Context())
	})
}

func TestMemoryStoreStateDoesNotWaitForCheckpointSync(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)

	if _, err := store.Observe(t.Context(), liveReport("checkpointed")); err != nil {
		t.Fatal(err)
	}

	requireStateDuringEachSync(t, store, gate, map[string]bool{"checkpointed": true}, func() error {
		return store.Flush(t.Context())
	})
}

func TestMemoryStoreStateSeesExternalJournalWrites(t *testing.T) {
	t.Parallel()

	store, _ := openSyncGatedStore(t)
	external := NewJournal(store.Path(), fixtureRules{})
	want := map[string]bool{}

	for _, step := range []struct {
		sessionID string
		before    func() error
	}{
		{"after-read", func() error { return nil }},
		{"after-command", func() error {
			_, err := store.Observe(t.Context(), liveReport("owner"))
			want["owner"] = true

			return err
		}},
		{"after-checkpoint", func() error { return store.Flush(t.Context()) }},
	} {
		if err := step.before(); err != nil {
			t.Fatal(err)
		}

		if _, err := store.State(t.Context(), Filter{}); err != nil {
			t.Fatal(err)
		}

		if _, err := external.Observe(t.Context(), liveReport(step.sessionID)); err != nil {
			t.Fatal(err)
		}

		want[step.sessionID] = true

		state, err := store.State(t.Context(), Filter{})
		if err != nil {
			t.Fatal(err)
		}

		if got := nativeSessionIDs(state.Sessions); !maps.Equal(got, want) {
			t.Fatalf("State %s = %v, want %v", step.sessionID, got, want)
		}
	}
}

func TestMemoryStoreCommandSyncFailureLeavesMemoryUnchanged(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)
	if _, err := store.Observe(t.Context(), liveReport("committed")); err != nil {
		t.Fatal(err)
	}

	requireMemory := func(when string) {
		t.Helper()

		store.stateMu.RLock()
		defer store.stateMu.RUnlock()

		if _, ok := store.snapshot.Sessions[sessionIDForObservation(liveReport("committed"))]; !ok {
			t.Fatalf("memory lost the committed session %s", when)
		}

		if _, ok := store.snapshot.Sessions[sessionIDForObservation(liveReport("unsynced"))]; ok {
			t.Fatalf("memory holds the unsynced session %s", when)
		}
	}

	revision := store.Revision()

	store.stateMu.RLock()
	changed := store.stateChanged
	store.stateMu.RUnlock()

	gate.armed.Store(true)

	done := make(chan error, 1)

	go func() {
		_, err := store.Observe(t.Context(), liveReport("unsynced"))
		done <- err
	}()

	<-gate.entered
	gate.armed.Store(false)
	requireMemory("during the sync")

	gate.release <- errInjectedSync

	if err := <-done; !errors.Is(err, errInjectedSync) {
		t.Fatalf("Observe error = %v, want injected sync failure", err)
	}

	requireMemory("after the failed sync")

	if got := store.Revision(); got != revision {
		t.Fatalf("Revision = %d after failed sync, want %d", got, revision)
	}

	select {
	case <-changed:
		t.Fatal("failed sync woke state subscribers")
	default:
	}
}

func TestMemoryStoreCommandSyncFailureKeepsEntry(t *testing.T) {
	t.Parallel()

	store, gate := openSyncGatedStore(t)
	gate.armed.Store(true)

	done := make(chan error, 1)

	go func() {
		_, err := store.Observe(t.Context(), liveReport("unsynced"))
		done <- err
	}()

	<-gate.entered
	gate.armed.Store(false)

	gate.release <- errInjectedSync

	if err := <-done; !errors.Is(err, errInjectedSync) {
		t.Fatalf("Observe error = %v, want injected sync failure", err)
	}

	want := map[string]bool{"unsynced": true}

	state, err := store.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if got := nativeSessionIDs(state.Sessions); !maps.Equal(got, want) {
		t.Fatalf("owner State = %v, want %v", got, want)
	}

	sessions, err := NewFileStore(store.Path(), fixtureRules{}).List(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if got := nativeSessionIDs(sessions); !maps.Equal(got, want) {
		t.Fatalf("file List = %v, want %v", got, want)
	}
}

func TestObserveReturnsOnCancelWhileFileLockHeld(t *testing.T) {
	t.Parallel()

	store, err := OpenMemoryStore(filepath.Join(t.TempDir(), "state.json"), fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})

	var releaseOnce sync.Once

	releaseHolder := func() { releaseOnce.Do(func() { close(release) }) }

	defer func() {
		releaseHolder()

		_ = store.Close()
	}()

	entered := make(chan struct{})

	var once atomic.Bool

	store.setFilesLockedForTest(func() {
		if once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})

	holderDone := make(chan error, 1)

	go func() {
		_, err := store.Observe(t.Context(), liveReport("holder"))
		holderDone <- err
	}()

	<-entered

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	waiterDone := make(chan error, 1)

	go func() {
		_, err := store.Observe(ctx, liveReport("waiter"))
		waiterDone <- err
	}()

	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("observe err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("observe still blocked after context deadline")
	}

	flushCtx, cancelFlush := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelFlush()

	if err := store.Flush(flushCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flush err = %v, want context.DeadlineExceeded", err)
	}

	releaseHolder()

	if err := <-holderDone; err != nil {
		t.Fatalf("holder observe err = %v", err)
	}
}
