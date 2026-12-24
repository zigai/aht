package registry

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestJournalReadersSeeUnflushedBrokerAndFallbackWrites(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := memory.Close(); err != nil {
			t.Error(err)
		}
	})

	observation := Observation{
		Harness:  harnessSecondary,
		At:       time.Time{},
		Subject:  ObservationIdentity{SessionID: "queued"},
		Evidence: &Report{Activity: new(ActivityRunning)},
	}

	saved, err := memory.Observe(t.Context(), observation)
	if err != nil {
		t.Fatal(err)
	}

	reader := NewFileStore(path, fixtureRules{})
	got, err := reader.Get(t.Context(), saved.ID)
	assertJournalActivity(t, got, err, ActivityRunning)
	observation.SetActivity(new(ActivityWaiting))

	if _, err := NewJournal(
		path,
		fixtureRules{},
	).ObserveBatch(t.Context(), []Observation{observation}); err != nil {
		t.Fatal(err)
	}

	got, err = reader.Get(t.Context(), saved.ID)
	assertJournalActivity(t, got, err, ActivityWaiting)

	got, err = memory.Get(t.Context(), saved.ID)
	if err != nil || got.Activity() == nil || *got.Activity() != ActivityWaiting {
		t.Fatalf("drain fallback journal: %+v, %v", got, err)
	}
}

func TestJournalSnapshotSequencePreventsReplayAfterCrash(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := memory.Close(); err != nil {
			t.Error(err)
		}
	})

	_, err = memory.Observe(
		t.Context(),
		Observation{
			Harness:  harnessSecondary,
			At:       time.Time{},
			Subject:  ObservationIdentity{SessionID: "gone"},
			Evidence: &Report{Lifecycle: new(NativeLifecycleEnd)},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(journalPath(path))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := memory.GC(t.Context(), 0); err != nil {
		t.Fatal(err)
	}

	if err := memory.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	writeJournalForTest(t, path, data)

	sessions, err := NewFileStore(path, fixtureRules{}).List(t.Context(), Filter{})
	if err != nil || len(sessions) != 0 {
		t.Fatalf("replayed checkpointed command: %+v, %v", sessions, err)
	}
}

func TestMemoryStoreOwnershipIsExclusiveAndReleased(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	if other, err := OpenMemoryStore(path, fixtureRules{}); !errors.Is(err, ErrStoreOwned) {
		if other != nil {
			_ = other.Close()
		}

		t.Fatalf("second owner: %v", err)
	}

	if err := memory.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJournalHeartbeatDoesNotAdvanceConsumerRevision(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := memory.Close(); err != nil {
			t.Error(err)
		}
	})

	now := time.Now().UTC()

	observation := Observation{
		Harness:  harnessSecondary,
		At:       now,
		Subject:  ObservationIdentity{SessionID: "heartbeat"},
		Evidence: &Report{Activity: new(ActivityRunning)},
	}
	if _, err := memory.Observe(t.Context(), observation); err != nil {
		t.Fatal(err)
	}

	before, err := memory.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	observation.At = now.Add(time.Second)
	if _, err := NewJournal(
		path,
		fixtureRules{},
	).ObserveBatch(t.Context(), []Observation{observation}); err != nil {
		t.Fatal(err)
	}

	after, err := memory.State(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if after.Revision != before.Revision {
		t.Fatalf("heartbeat revision = %d, want %d", after.Revision, before.Revision)
	}
}

func TestJournalDiscardsUncommittedPartialTail(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := memory.Close(); err != nil {
			t.Error(err)
		}
	})

	if err := os.WriteFile(journalPath(path), []byte(`{"sequence":`), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := NewJournal(
		path,
		fixtureRules{},
	).Observe(t.Context(), Observation{
		Harness: harnessSecondary,
		At:      time.Time{},
		Subject: ObservationIdentity{
			SessionID: "complete",
		},
		Evidence: &Report{
			Activity: new(
				ActivityRunning,
			),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := memory.Get(t.Context(), saved.ID)
	if err != nil || got.Activity() == nil || *got.Activity() != ActivityRunning {
		t.Fatalf("complete report after partial tail: %+v, %v", got, err)
	}
}

func assertJournalActivity(t *testing.T, session Session, err error, want Activity) {
	t.Helper()

	if err != nil || session.Activity() == nil || *session.Activity() != want {
		t.Fatalf("journal activity = %+v, %v; want %s", session, err, want)
	}
}

func writeJournalForTest(t *testing.T, path string, data []byte) {
	t.Helper()

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})

	if err := root.WriteFile("state.json.journal.jsonl", data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFallbackReportSurvivesNewerMemoryHeartbeat(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "registry.json")
	durable := NewJournal(path, fixtureRules{})
	// Younger than the broker's tombstone TTL, so only the fallback GC removes it.
	base := time.Now().UTC().Add(-5 * time.Minute)
	running, waiting := ActivityRunning, ActivityWaiting
	process := ProcessIdentity{PID: 123, StartIdentity: "boot:123"}
	report := Observation{
		Harness:  harnessSecondary,
		At:       base,
		Subject:  ObservationIdentity{SessionID: "fallback"},
		Evidence: &Report{Activity: &running, Process: &process},
	}

	durable.setNowForTest(func() time.Time { return base })

	session, err := durable.Observe(t.Context(), report)
	if err != nil {
		t.Fatal(err)
	}

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	memory.setNowForTest(func() time.Time { return base.Add(2 * time.Second) })

	present := true

	_, err = memory.Observe(
		t.Context(),
		Observation{
			Harness:  harnessSecondary,
			At:       base.Add(2 * time.Second),
			Subject:  ObservationIdentity{},
			Evidence: &Sighting{Process: process, Present: present},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	durable.setNowForTest(func() time.Time { return base.Add(time.Second) })
	report.SetActivity(&waiting)

	report.At = base.Add(time.Second)
	if _, err := durable.Observe(t.Context(), report); err != nil {
		t.Fatal(err)
	}

	got, err := memory.Get(t.Context(), session.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.Activity() == nil || *got.Activity() != waiting {
		t.Fatalf(
			"fallback report lost behind newer process heartbeat: activity = %v, want waiting",
			got.Activity(),
		)
	}

	if got.Observations.Process == nil ||
		!got.Observations.Process.ObservedAt.Equal(base.Add(2*time.Second)) {
		t.Fatalf("newer process evidence lost: %+v", got.Observations.Process)
	}
}

func TestFallbackGCCannotBeResurrectedByMemoryFlush(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "registry.json")
	durable := NewJournal(path, fixtureRules{})
	// Younger than the broker's tombstone TTL, so only the fallback GC removes it.
	base := time.Now().UTC().Add(-5 * time.Minute)

	durable.setNowForTest(func() time.Time { return base })

	end, idle := NativeLifecycleEnd, ActivityIdle

	ended, err := durable.Observe(
		t.Context(),
		Observation{
			Harness:  harnessSecondary,
			At:       base,
			Subject:  ObservationIdentity{SessionID: "expired"},
			Evidence: &Report{Lifecycle: &end},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	live, err := durable.Observe(
		t.Context(),
		Observation{
			Harness:  harnessSecondary,
			At:       base,
			Subject:  ObservationIdentity{SessionID: "retained"},
			Evidence: &Report{Activity: &idle},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	durable.setNowForTest(func() time.Time { return base.Add(time.Hour) })

	result, err := durable.GC(t.Context(), time.Minute)
	if err != nil || result.Deleted != 1 {
		t.Fatalf("GC = %+v, %v", result, err)
	}

	if err := memory.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := durable.Get(t.Context(), ended.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("GC tombstone resurrected by broker flush: %v", err)
	}

	if _, err := memory.Get(t.Context(), ended.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("GC tombstone retained by broker: %v", err)
	}

	if _, err := durable.Get(t.Context(), live.ID); err != nil {
		t.Fatalf("retained live session: %v", err)
	}
}

func TestMemoryStoreJournalsEndedProcessBeforeLateReport(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := memory.Close(); err != nil {
			t.Error(err)
		}
	})

	process := ProcessIdentity{
		PID:            100,
		PPID:           1,
		ProcessGroupID: 100,
		Foreground:     true,
		StartIdentity:  "boot:100",
		Executable:     "/bin/agent",
	}
	if _, err := memory.Observe(
		t.Context(),
		Observation{Harness: harnessPrimary, Evidence: &Sighting{Process: process, Present: false}},
	); err != nil {
		t.Fatal(err)
	}

	late := Observation{
		Harness:  harnessPrimary,
		Subject:  ObservationIdentity{SessionID: "late"},
		Evidence: &Report{Activity: new(ActivityIdle), Process: &process},
	}
	if _, err := memory.Observe(t.Context(), late); !errors.Is(err, ErrProcessEnded) {
		t.Fatalf("late report from ended process: %v, want ErrProcessEnded", err)
	}

	sessions, err := NewFileStore(path, fixtureRules{}).List(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 0 {
		t.Fatalf("disk replay recreated sessions the tracker rejected: %+v", sessions)
	}
}

func TestOwnerKeepsServingAfterFallbackWriteItCannotReplay(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	first, second := retentionProcess(100), retentionProcess(200)
	running, idle := ActivityRunning, ActivityIdle

	owner, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = owner.Close() })

	now := base

	owner.setNowForTest(func() time.Time { return now })

	if _, err := owner.Observe(ctx, Observation{
		Harness: harnessPrimary,
		At:      base,
		Subject: ObservationIdentity{SessionID: "shared"},
		Evidence: &Report{
			Reporter: Reporter{Integration: "primary-extension"},
			Activity: &running,
			Process:  &first,
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := owner.Observe(ctx, Observation{
		Harness:  harnessPrimary,
		At:       base.Add(time.Second),
		Evidence: &Sighting{Process: first, Present: true},
	}); err != nil {
		t.Fatal(err)
	}

	if err := owner.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// A heartbeat sighting the owner keeps only in memory.
	now = base.Add(time.Minute)
	if _, err := owner.Observe(ctx, Observation{
		Harness:  harnessPrimary,
		At:       now,
		Evidence: &Sighting{Process: first, Present: true},
	}); err != nil {
		t.Fatal(err)
	}

	fallback := NewJournal(path, fixtureRules{})
	fallback.setNowForTest(func() time.Time { return base.Add(61 * time.Second) })

	if _, err := fallback.Observe(ctx, Observation{
		Harness: harnessPrimary,
		At:      base.Add(30 * time.Second),
		Subject: ObservationIdentity{SessionID: "shared"},
		Evidence: &Report{
			Reporter: Reporter{Integration: "primary-extension"},
			Activity: &idle,
			Process:  &second,
		},
	}); err != nil {
		t.Fatalf("fallback write rejected: %v", err)
	}

	if _, err := owner.State(ctx, Filter{}); err != nil {
		t.Fatalf("owner State after fallback write: %v", err)
	}

	if _, err := owner.Observe(ctx, Observation{
		Harness:  harnessPrimary,
		At:       now,
		Subject:  ObservationIdentity{SessionID: "unrelated"},
		Evidence: &Report{Reporter: Reporter{Integration: "primary-extension"}, Activity: &running},
	}); err != nil {
		t.Fatalf("owner Observe after fallback write: %v", err)
	}

	if err := owner.Flush(ctx); err != nil {
		t.Fatalf("owner Flush after fallback write: %v", err)
	}
}

type allHarnessRules struct{ fixtureRules }

func (allHarnessRules) Known(id Harness) bool { return id != "" }

func TestJournalResetRecoversUnreadableJournal(t *testing.T) {
	t.Parallel()

	running := ActivityRunning
	report := func(harness Harness) Observation {
		return Observation{
			Harness: harness,
			At:      time.Now().UTC(),
			Subject: ObservationIdentity{SessionID: "before-reset"},
			Evidence: &Report{
				Reporter: Reporter{Integration: "primary-extension"},
				Activity: &running,
			},
		}
	}

	tests := []struct {
		name    string
		corrupt func(t *testing.T, path string)
	}{
		{
			name: "corrupt journal line",
			corrupt: func(t *testing.T, path string) {
				t.Helper()

				if _, err := NewJournal(
					path,
					fixtureRules{},
				).Observe(t.Context(), report(harnessPrimary)); err != nil {
					t.Fatal(err)
				}

				writeJournalForTest(t, path, []byte("{not json}\n"))
			},
		},
		{
			name: "journal entry for a harness this build does not know",
			corrupt: func(t *testing.T, path string) {
				t.Helper()

				// While an owner holds the store, fallback writes stay in the journal.
				owner, err := openOwnerLock(ownerLockPath(path))
				if err != nil {
					t.Fatal(err)
				}

				if _, err := NewJournal(
					path,
					allHarnessRules{},
				).Observe(t.Context(), report("invalid")); err != nil {
					t.Fatal(err)
				}

				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.json")
			test.corrupt(t, path)

			store := NewJournal(path, fixtureRules{})
			if _, err := store.Reset(t.Context()); err != nil {
				t.Fatalf("Reset: %v", err)
			}

			sessions, err := store.List(t.Context(), Filter{})
			if err != nil {
				t.Fatalf("List after reset: %v", err)
			}

			if len(sessions) != 0 {
				t.Fatalf("sessions after reset = %d, want 0", len(sessions))
			}

			owner, err := OpenMemoryStore(path, fixtureRules{})
			if err != nil {
				t.Fatalf("OpenMemoryStore after reset: %v", err)
			}

			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestJournalReplayMatchesMemoryFoldForMixedAbsentAndNativeBatch(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	process := retentionProcess(311)

	memory, err := OpenMemoryStore(path, fixtureRules{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = memory.Close() })

	memory.setNowForTest(func() time.Time { return base })

	if _, err := memory.Observe(ctx, Observation{
		Harness:  harnessPrimary,
		At:       base,
		Evidence: &Sighting{Process: process, Present: true},
	}); err != nil {
		t.Fatal(err)
	}

	start := NativeLifecycleStart
	idle := ActivityIdle

	if _, err := memory.ObserveBatch(ctx, []Observation{
		{
			Harness:  harnessPrimary,
			At:       base.Add(time.Second),
			Evidence: &Sighting{Process: process, Present: false},
		},
		{
			Harness: harnessPrimary,
			At:      base.Add(2 * time.Second),
			Subject: ObservationIdentity{SessionID: "late-start"},
			Evidence: &Report{
				Event:     "session_start",
				Lifecycle: &start,
				Activity:  &idle,
				Process:   &process,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	inMemory, err := memory.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	replayed, err := NewFileStore(path, fixtureRules{}).List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(inMemory) != len(replayed) {
		t.Fatalf(
			"replayed sessions = %d, want %d to match in-memory fold",
			len(replayed),
			len(inMemory),
		)
	}

	for index := range inMemory {
		if inMemory[index].ID != replayed[index].ID ||
			inMemory[index].Presence() != replayed[index].Presence() {
			t.Fatalf(
				"replayed session[%d] = %+v, want %+v",
				index,
				replayed[index],
				inMemory[index],
			)
		}
	}
}

func TestJournalRejectsDamagedSequences(t *testing.T) {
	t.Parallel()

	entry := func(seq uint64, id string) journalEntry {
		return journalEntry{
			Sequence:   seq,
			ReceivedAt: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
			Observations: []Observation{{
				Harness:  harnessPrimary,
				Subject:  ObservationIdentity{SessionID: id},
				Evidence: &Report{Activity: new(ActivityIdle)},
			}},
		}
	}

	encode := func(t *testing.T, entries ...journalEntry) []byte {
		t.Helper()

		var data []byte

		for _, e := range entries {
			line, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}

			data = append(data, line...)
			data = append(data, '\n')
		}

		return data
	}

	tests := []struct {
		name        string
		snapshotSeq uint64
		entries     []journalEntry
	}{
		{
			name:        "out of order",
			snapshotSeq: 0,
			entries:     []journalEntry{entry(2, "second"), entry(1, "first")},
		},
		{
			name:        "missing first entry",
			snapshotSeq: 0,
			entries:     []journalEntry{entry(2, "second")},
		},
		{
			name:        "gap between entries",
			snapshotSeq: 0,
			entries:     []journalEntry{entry(1, "first"), entry(3, "third")},
		},
		{
			name:        "duplicate entry",
			snapshotSeq: 0,
			entries:     []journalEntry{entry(1, "first"), entry(1, "dup")},
		},
		{
			name:        "duplicate below snapshot sequence",
			snapshotSeq: 2,
			entries:     []journalEntry{entry(2, "a"), entry(2, "b")},
		},
		{
			name:        "zero sequence",
			snapshotSeq: 0,
			entries:     []journalEntry{entry(0, "zero")},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.json")
			snap := newSnapshot()
			snap.JournalSequence = tc.snapshotSeq

			if err := writeSnapshotAtomic(path, snap); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(journalPath(path), encode(t, tc.entries...), 0o600); err != nil {
				t.Fatal(err)
			}

			_, listErr := NewJournal(path, fixtureRules{}).List(context.Background(), Filter{})
			if !errors.Is(listErr, ErrCorruptStore) {
				t.Fatalf("Journal.List error = %v, want ErrCorruptStore", listErr)
			}

			memory, err := OpenMemoryStore(path, fixtureRules{})
			if !errors.Is(err, ErrCorruptStore) {
				if memory != nil {
					_ = memory.Close()
				}

				t.Fatalf("OpenMemoryStore error = %v, want ErrCorruptStore", err)
			}
		})
	}

	t.Run("live memory store detects damaged journal", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "state.json")

		memory, err := OpenMemoryStore(path, fixtureRules{})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = memory.Close() })

		if _, err := memory.Observe(t.Context(), Observation{
			Harness:  harnessPrimary,
			Subject:  ObservationIdentity{SessionID: "initial"},
			Evidence: &Report{Activity: new(ActivityIdle)},
		}); err != nil {
			t.Fatal(err)
		}

		if err := memory.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(
			journalPath(path),
			encode(t, entry(2, "second"), entry(1, "first")),
			0o600,
		); err != nil {
			t.Fatal(err)
		}

		if _, err := memory.List(t.Context(), Filter{}); !errors.Is(err, ErrCorruptStore) {
			t.Fatalf("MemoryStore.List error = %v, want ErrCorruptStore", err)
		}
	})

	t.Run("reset entry skipping sequences remains valid", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "state.json")
		snap := newSnapshot()
		snap.JournalSequence = 2

		if err := writeSnapshotAtomic(path, snap); err != nil {
			t.Fatal(err)
		}

		resetEntry := journalEntry{
			Sequence:   5,
			ReceivedAt: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
			Reset:      true,
		}
		if err := os.WriteFile(journalPath(path), encode(t, resetEntry), 0o600); err != nil {
			t.Fatal(err)
		}

		sessions, err := NewJournal(path, fixtureRules{}).List(context.Background(), Filter{})
		if err != nil || len(sessions) != 0 {
			t.Fatalf("List after reset = %v, %v; want empty, nil", sessions, err)
		}
	})
}
