package registry_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/pkg/registry"
)

func TestHookAuthorityRequiresCurrentLiveReport(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	for _, test := range []struct {
		name      string
		age       time.Duration
		replaced  bool
		ended     bool
		retain    bool
		want      registry.HookEvaluation
		authority registry.Authority
	}{
		{
			name: "matching live report",
			want: registry.HookEvaluation{
				Active: true, Fresh: true, ProcessMatches: true, Reason: "matching_live_process_report",
			},
			authority: registry.AuthorityHook,
		},
		{
			name: "replaced process", replaced: true,
			want: registry.HookEvaluation{Reason: "agent_process_replaced"}, authority: registry.AuthorityScreen,
		},
		{
			name: "ended integration", ended: true,
			want: registry.HookEvaluation{Reason: "integration_ended"}, authority: registry.AuthorityScreen,
		},
		{
			name: "future report", age: -time.Second,
			want: registry.HookEvaluation{
				ProcessMatches: true, Reason: "integration_observation_from_future",
			},
			authority: registry.AuthorityScreen,
		},
		{
			name: "expired report", age: registry.IntegrationActivityLease + time.Second,
			want: registry.HookEvaluation{
				ProcessMatches: true, Reason: "integration_report_stale",
			},
			authority: registry.AuthorityScreen,
		},
		{
			name: "retained expired report", age: registry.IntegrationActivityLease + time.Second, retain: true,
			want: registry.HookEvaluation{
				ProcessMatches: true, Reason: "integration_report_stale",
			},
			authority: registry.AuthorityHook,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			process := registry.ProcessIdentity{PID: 42, StartIdentity: "boot:42"}

			session := registry.Session{
				Harness: "agent",
				Process: &process,
				Liveness: registry.NewLiveness(
					registry.PresenceLive,
					registry.ActivityValue(nil),
					nil,
					time.Time{},
					"",
				),
				Observations: registry.Observations{Native: &registry.NativeObservation{
					Activity: new(registry.ActivityRunning),
					Process:  process,
					Reporter: registry.Reporter{
						Integration: "agent-extension",
					},
					ObservedAt: now.Add(-test.age),
				}},
			}
			if test.replaced {
				session.Observations.Native.Process.StartIdentity = "boot:old"
			}

			if test.ended {
				session.Observations.Native.Presence = new(registry.PresenceGone)
			}

			policy := (behaviorRules{}).Policy(session.Harness)

			policy.RetainNativeActivity = test.retain
			if got := registry.EvaluateHook(session, policy, now); got != test.want {
				t.Fatalf("hook evaluation = %+v, want %+v", got, test.want)
			}

			if got, _ := registry.ActivityAuthority(session, policy, now); got != test.authority {
				t.Fatalf("activity authority = %q, want %q", got, test.authority)
			}
		})
	}
}

func TestNativeSessionSwitchOnSameProcessPreservesEndedHistory(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Minute)
	process := &registry.ProcessIdentity{PID: 84, StartIdentity: "boot:84"}
	start := registry.NativeLifecycleStart
	live := registry.PresenceLive
	idle := registry.ActivityIdle

	first, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("secondary"),
			At:      at,
			Subject: registry.ObservationIdentity{SessionID: "old-session"},
			Evidence: &registry.Report{
				Event:     "session_start",
				Lifecycle: &start,
				Claim:     &live,
				Activity:  &idle,
				Process:   process,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	second, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("secondary"),
			At:      at.Add(time.Second),
			Subject: registry.ObservationIdentity{SessionID: "new-session"},
			Evidence: &registry.Report{
				Event:    "session_start",
				Claim:    &live,
				Activity: &idle,
				Process:  process,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if first.ID == second.ID || second.SessionID != "new-session" ||
		second.Presence() != registry.PresenceLive {
		t.Fatalf("session switch overwrote identity: first=%#v second=%#v", first, second)
	}

	sessions, err := store.List(ctx, registry.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 2 {
		t.Fatalf("session history count = %d, want 2: %#v", len(sessions), sessions)
	}

	for _, session := range sessions {
		switch session.SessionID {
		case "old-session":
			if session.ID != first.ID || session.Presence() != registry.PresenceGone ||
				session.Activity() != nil {
				t.Fatalf("old session was not retired: %#v", session)
			}
		case "new-session":
			if session.ID != second.ID || session.Presence() != registry.PresenceLive {
				t.Fatalf("new session is not live: %#v", session)
			}
		default:
			t.Fatalf("unexpected session history row: %#v", session)
		}
	}

	present := true

	observed, err := store.Observe(
		ctx,
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       at.Add(2 * time.Second),
			Subject:  registry.ObservationIdentity{},
			Evidence: &registry.Sighting{Process: *process, Present: present},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if observed.ID != second.ID {
		t.Fatalf(
			"process-only observation matched %q, want current session %q",
			observed.ID,
			second.ID,
		)
	}
}

func TestStaleNativeStartDoesNotReviveGoneSession(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Minute)
	identity := registry.ObservationIdentity{SessionPath: "/tmp/secondary-stale.json"}
	process := &registry.ProcessIdentity{PID: 85, StartIdentity: "boot:85"}

	if _, err := store.Observe(
		ctx,
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       at,
			Subject:  identity,
			Evidence: &registry.Sighting{Process: *process, Present: true},
		},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Observe(
		ctx,
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       at.Add(10 * time.Second),
			Subject:  identity,
			Evidence: &registry.Sighting{Process: *process, Present: false},
		},
	); err != nil {
		t.Fatal(err)
	}

	start := registry.NativeLifecycleStart
	live := registry.PresenceLive
	idle := registry.ActivityIdle

	observed, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("secondary"),
			At:      at.Add(5 * time.Second),
			Subject: identity,
			Evidence: &registry.Report{
				Event:     "session_start",
				Lifecycle: &start,
				Claim:     &live,
				Activity:  &idle,
				Process:   process,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if observed.Presence() != registry.PresenceGone || observed.Activity() != nil {
		t.Fatalf("stale start revived gone session: %#v", observed)
	}

	if _, err := store.List(ctx, registry.Filter{}); err != nil {
		t.Fatalf("stale start corrupted store: %v", err)
	}
}

func TestDelayedGoneEvidenceDoesNotOverwriteNewerLivePresence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		initial      func(registry.ProcessIdentity, registry.ObservationIdentity, time.Time) registry.Observation
		delayed      func(registry.ProcessIdentity, registry.ObservationIdentity, time.Time) registry.Observation
		wantActivity registry.Activity
	}{
		{
			name: "process absence after native activity",
			initial: func(
				process registry.ProcessIdentity,
				identity registry.ObservationIdentity,
				at time.Time,
			) registry.Observation {
				live := registry.PresenceLive
				idle := registry.ActivityIdle

				return registry.Observation{
					Harness: registry.Harness("secondary"),
					At:      at,
					Subject: identity,
					Evidence: &registry.Report{
						Event:    "agent_settled",
						Claim:    &live,
						Activity: &idle,
						Process:  &process,
					},
				}
			},
			delayed: func(
				process registry.ProcessIdentity,
				identity registry.ObservationIdentity,
				at time.Time,
			) registry.Observation {
				return registry.Observation{
					Harness:  registry.Harness("secondary"),
					At:       at,
					Subject:  identity,
					Evidence: &registry.Sighting{Process: process, Present: false},
				}
			},
			wantActivity: registry.ActivityIdle,
		},
		{
			name: "native end after process presence",
			initial: func(
				process registry.ProcessIdentity,
				identity registry.ObservationIdentity,
				at time.Time,
			) registry.Observation {
				return registry.Observation{
					Harness:  registry.Harness("secondary"),
					At:       at,
					Subject:  identity,
					Evidence: &registry.Sighting{Process: process, Present: true},
				}
			},
			delayed: func(
				process registry.ProcessIdentity,
				identity registry.ObservationIdentity,
				at time.Time,
			) registry.Observation {
				end := registry.NativeLifecycleEnd
				gone := registry.PresenceGone

				return registry.Observation{
					Harness: registry.Harness("secondary"),
					At:      at,
					Subject: identity,
					Evidence: &registry.Report{
						Event:     "session_end",
						Lifecycle: &end,
						Claim:     &gone,
						Process:   &process,
					},
				}
			},
			wantActivity: registry.ActivityUnknown,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := registry.NewJournal(
				filepath.Join(t.TempDir(), "sessions.json"),
				behaviorRules{},
			)
			ctx := context.Background()
			at := time.Date(2026, 8, 12, 7, 0, 0, 0, time.UTC)
			identity := registry.ObservationIdentity{SessionID: "newer-live"}

			process := registry.ProcessIdentity{PID: 86, StartIdentity: "boot:86"}
			if _, err := store.Observe(ctx, test.initial(process, identity, at)); err != nil {
				t.Fatal(err)
			}

			session, err := store.Observe(
				ctx,
				test.delayed(process, identity, at.Add(-time.Second)),
			)
			if err != nil {
				t.Fatal(err)
			}

			if session.Presence() != registry.PresenceLive || session.Activity() == nil ||
				*session.Activity() != test.wantActivity ||
				!session.PresenceChangedAt.Equal(at) {
				t.Fatalf("delayed gone evidence overwrote newer live state: %#v", session)
			}
		})
	}
}

func TestDelayedProcessPresenceDoesNotReviveNewerNativeGoneState(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	ctx := context.Background()
	at := time.Date(2026, 8, 12, 8, 0, 0, 0, time.UTC)
	identity := registry.ObservationIdentity{SessionID: "newer-gone"}
	process := registry.ProcessIdentity{PID: 87, StartIdentity: "boot:87"}
	gone := registry.PresenceGone

	session, err := store.Observe(
		ctx,
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       at,
			Subject:  identity,
			Evidence: &registry.Report{Event: "session_end", Claim: &gone, Process: &process},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceGone {
		t.Fatalf("native gone state = %#v", session)
	}

	session, err = store.Observe(
		ctx,
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       at.Add(-time.Second),
			Subject:  identity,
			Evidence: &registry.Sighting{Process: process, Present: true},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceGone || session.Activity() != nil ||
		!session.PresenceChangedAt.Equal(at) {
		t.Fatalf("delayed process presence revived newer gone state: %#v", session)
	}
}

func TestNativeActivityResumesDurableIdentityAcrossProcessIncarnations(t *testing.T) {
	t.Parallel()

	for _, observerFirst := range []bool{false, true} {
		name := "native_first"
		if observerFirst {
			name = "observer_first"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			store := registry.NewJournal(
				filepath.Join(t.TempDir(), "sessions.json"),
				behaviorRules{},
			)
			at := time.Now().UTC().Add(-time.Minute)
			identity := registry.ObservationIdentity{SessionID: "recorded-other-session"}
			oldProcess := registry.ProcessIdentity{PID: 91, StartIdentity: "boot:91"}
			newProcess := registry.ProcessIdentity{PID: 91, StartIdentity: "boot:92"}

			ended, err := store.Observe(
				ctx,
				registry.Observation{
					Harness: registry.Harness("other"),
					At:      at,
					Subject: identity,
					Evidence: &registry.Report{
						Event: "SessionEnd",
						Lifecycle: new(
							registry.NativeLifecycleEnd,
						),
						Claim:   new(registry.PresenceGone),
						Process: &oldProcess,
						Listing: &registry.Listing{
							ResumeCommand: []string{
								"other",
								"session",
								"--resume",
								"--session-id",
								identity.SessionID,
							},
						},
					},
				},
			)
			if err != nil {
				t.Fatal(err)
			}

			processObservation := registry.Observation{
				Harness:  registry.Harness("other"),
				At:       at.Add(time.Second),
				Subject:  registry.ObservationIdentity{},
				Evidence: &registry.Sighting{Process: newProcess, Present: true},
			}
			if observerFirst {
				if _, err = store.Observe(ctx, processObservation); err != nil {
					t.Fatal(err)
				}
			}

			resumed, err := store.Observe(
				ctx,
				registry.Observation{
					Harness: registry.Harness("other"),
					At:      at.Add(2 * time.Second),
					Subject: identity,
					Evidence: &registry.Report{
						Event:    "UserPromptSubmit",
						Activity: new(registry.ActivityRunning),
						Process:  &newProcess,
					},
				},
			)
			if err != nil {
				t.Fatal(err)
			}

			if resumed.ID != ended.ID || resumed.SessionID != identity.SessionID ||
				resumed.Presence() != registry.PresenceLive ||
				resumed.Activity() == nil ||
				*resumed.Activity() != registry.ActivityRunning ||

				resumed.Process == nil || !resumed.Process.Equal(newProcess) {
				t.Fatalf("resume lost durable identity or running incarnation: %#v", resumed)
			}

			if resumed.Observations.Native.Event != "UserPromptSubmit" ||
				resumed.Observations.Native.Lifecycle != nil ||
				!resumed.Observations.Native.Process.Equal(newProcess) ||
				len(resumed.ResumeCommand) != 5 ||
				resumed.ResumeCommand[4] != identity.SessionID {
				t.Fatalf("resume changed native provenance or recorded resume target: %#v", resumed)
			}

			if !observerFirst {
				processObservation.At = at.Add(3 * time.Second)
				if _, err = store.Observe(ctx, processObservation); err != nil {
					t.Fatal(err)
				}
			}
			// The old process's delayed native callback must not rebind the
			// resumed session, even though it is newer than its original end.
			_, err = store.Observe(
				ctx,
				registry.Observation{
					Harness: registry.Harness("other"),
					At:      at.Add(time.Second),
					Subject: identity,
					Evidence: &registry.Report{
						Event:    "Stop",
						Activity: new(registry.ActivityIdle),
						Process:  &oldProcess,
					},
				},
			)
			if err != nil {
				t.Fatalf("stale prior-incarnation callback error = %v, want drop", err)
			}

			sessions, err := store.List(ctx, registry.Filter{})
			if err != nil {
				t.Fatal(err)
			}

			if len(sessions) != 1 || sessions[0].ID != ended.ID ||
				sessions[0].Presence() != registry.PresenceLive || sessions[0].Activity() == nil ||
				*sessions[0].Activity() != registry.ActivityRunning || sessions[0].Process == nil ||
				!sessions[0].Process.Equal(newProcess) {
				t.Fatalf("resume left duplicate or stale state: %#v", sessions)
			}
		})
	}
}

func TestNativeActivityCannotResurrectRetiredIncarnation(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"same_process", "missing_process", "incomplete_process", "pre_end", "terminal"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			store := registry.NewJournal(
				filepath.Join(t.TempDir(), "sessions.json"),
				behaviorRules{},
			)
			at := time.Now().UTC().Add(-time.Minute)
			identity := registry.ObservationIdentity{SessionID: "retired-other-session"}
			oldProcess := registry.ProcessIdentity{PID: 93, StartIdentity: "boot:93"}

			ended, err := store.Observe(
				ctx,
				registry.Observation{
					Harness: registry.Harness("other"),
					At:      at,
					Subject: identity,
					Evidence: &registry.Report{
						Event: "SessionEnd",
						Lifecycle: new(
							registry.NativeLifecycleEnd,
						),
						Claim:   new(registry.PresenceGone),
						Process: &oldProcess,
					},
				},
			)
			if err != nil {
				t.Fatal(err)
			}

			incoming := registry.Observation{
				Harness: registry.Harness("other"),
				At:      at.Add(time.Second),
				Subject: identity,
				Evidence: &registry.Report{
					Event: "UserPromptSubmit",
					Activity: new(
						registry.ActivityRunning,
					),
					Process: &registry.ProcessIdentity{PID: 94, StartIdentity: "boot:94"},
				},
			}

			switch name {
			case "same_process":
				incoming.SetProcess(&oldProcess)
			case "missing_process":
				incoming.SetProcess(nil)
			case "incomplete_process":
				incoming.ProcessIdentity().StartIdentity = ""
			case "pre_end":
				incoming.At = at.Add(-time.Second)
			case "terminal":
				incoming.Report().Event = "SessionEnd"
				incoming.SetActivity(nil)
				incoming.Report().Lifecycle = new(registry.NativeLifecycleEnd)
				incoming.Report().Claim = new(registry.PresenceGone)
			}

			_, err = store.Observe(ctx, incoming)
			if name == "incomplete_process" && err == nil {
				t.Fatal("incomplete process identity was accepted")
			}

			if name != "incomplete_process" && err != nil {
				t.Fatal(err)
			}

			session, err := store.Get(ctx, ended.ID)
			if err != nil {
				t.Fatal(err)
			}

			if session.Presence() != registry.PresenceGone || session.Activity() != nil ||
				session.Process == nil || !session.Process.Equal(oldProcess) ||
				session.Observations.Native.Event != "SessionEnd" || !session.PresenceChangedAt.Equal(at) {
				t.Fatalf("post-end callback resurrected or changed terminal evidence: %#v", session)
			}
		})
	}
}

func TestNativeTerminalAndResumeReduction(t *testing.T) {
	t.Parallel()
	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	base := time.Now().UTC().Add(-time.Minute)
	start := registry.NativeLifecycleStart
	idle := registry.ActivityIdle

	session, err := store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base,
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Report{Event: "test", Lifecycle: &start, Activity: &idle},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceUnknown || session.Activity() == nil ||
		*session.Activity() != registry.ActivityIdle {
		t.Fatalf("start reduction: %#v", session)
	}

	end := registry.NativeLifecycleEnd

	session, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base.Add(time.Second),
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Report{Event: "test", Lifecycle: &end},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceGone || session.Activity() != nil {
		t.Fatalf("end reduction: %#v", session)
	}

	processPresent := true
	process := &registry.ProcessIdentity{PID: 12, StartIdentity: "boot:12"}

	session, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base.Add(1500 * time.Millisecond),
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Sighting{Process: *process, Present: processPresent},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceGone {
		t.Fatalf("post-terminal process revived session: %#v", session)
	}

	running := registry.ActivityRunning

	session, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base.Add(2 * time.Second),
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Report{Event: "test", Activity: &running},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceGone || session.Activity() != nil ||
		session.Observations.Native.Lifecycle == nil ||
		*session.Observations.Native.Lifecycle != registry.NativeLifecycleEnd {
		t.Fatalf("post-terminal activity changed evidence: %#v", session)
	}

	resume := registry.NativeLifecycleResume

	session, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base.Add(3 * time.Second),
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Report{Event: "test", Lifecycle: &resume},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceUnknown {
		t.Fatalf("resume should await process evidence: %#v", session)
	}

	session, err = store.Observe(
		context.Background(),
		registry.Observation{
			Harness:  registry.Harness("secondary"),
			At:       base.Add(4 * time.Second),
			Subject:  registry.ObservationIdentity{SessionID: "s"},
			Evidence: &registry.Sighting{Process: *process, Present: processPresent},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceLive {
		t.Fatalf("process did not bind resumed generation: %#v", session)
	}
}

func TestTurnEndAfterSessionEndKeepsSessionEnded(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Add(-time.Minute)
	process := registry.ProcessIdentity{PID: 95, StartIdentity: "boot:95"}
	identity := registry.ObservationIdentity{SessionID: "shutdown-turn-end"}
	report := func(at time.Time, evidence *registry.Report) registry.Observation {
		evidence.Reporter = registry.Reporter{Integration: "secondary-hook"}
		evidence.Process = &process

		return registry.Observation{
			Harness: registry.Harness("secondary"), At: at, Subject: identity, Evidence: evidence,
		}
	}
	running, idle := registry.ActivityRunning, registry.ActivityIdle
	turn := report(base, &registry.Report{Event: "UserPromptSubmit", Activity: &running})
	end := report(base.Add(time.Second), &registry.Report{
		Event:     "SessionEnd",
		Lifecycle: new(registry.NativeLifecycleEnd),
		Claim:     new(registry.PresenceGone),
	})
	// The shutdown turn-end hook runs after the session end hook.
	turnEnd := report(base.Add(time.Second+5*time.Millisecond), &registry.Report{
		Event: "Stop", Activity: &idle,
	})

	for name, arrivals := range map[string][]registry.Observation{
		"end arrives first":      {end, turnEnd},
		"turn end arrives first": {turnEnd, end},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			store := registry.NewJournal(
				filepath.Join(t.TempDir(), "sessions.json"),
				behaviorRules{},
			)

			session, err := store.Observe(ctx, turn)
			if err != nil {
				t.Fatal(err)
			}

			for _, observation := range arrivals {
				if _, err := store.Observe(ctx, observation); err != nil {
					t.Fatal(err)
				}
			}

			session, err = store.Get(ctx, session.ID)
			if err != nil {
				t.Fatal(err)
			}

			if session.Presence() != registry.PresenceGone || session.Activity() != nil ||
				session.Observations.Native == nil ||
				session.Observations.Native.Event != "SessionEnd" {
				t.Fatalf(
					"turn end after the session end replaced it: presence %s, activity %v, native %#v",
					session.Presence(),
					registry.ActivityValue(session.Activity()),
					session.Observations.Native,
				)
			}
		})
	}
}

func TestSessionEndOlderThanResumeStaysStale(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	base := time.Now().UTC().Add(-time.Minute)
	process := registry.ProcessIdentity{PID: 96, StartIdentity: "boot:96"}
	identity := registry.ObservationIdentity{SessionID: "resumed-before-end"}
	idle := registry.ActivityIdle

	for _, observation := range []registry.Observation{
		{
			Harness: registry.Harness("secondary"), At: base, Subject: identity,
			Evidence: &registry.Report{Event: "SessionStart", Activity: &idle, Process: &process},
		},
		{
			Harness: registry.Harness("secondary"), At: base.Add(2 * time.Second), Subject: identity,
			Evidence: &registry.Report{
				Event:     "SessionStart",
				Lifecycle: new(registry.NativeLifecycleResume),
				Activity:  &idle,
				Process:   &process,
			},
		},
	} {
		if _, err := store.Observe(ctx, observation); err != nil {
			t.Fatal(err)
		}
	}

	session, err := store.Observe(ctx, registry.Observation{
		Harness: registry.Harness("secondary"), At: base.Add(time.Second), Subject: identity,
		Evidence: &registry.Report{
			Event:     "SessionEnd",
			Lifecycle: new(registry.NativeLifecycleEnd),
			Claim:     new(registry.PresenceGone),
			Process:   &process,
		},
	})
	if err == nil && session.Presence() == registry.PresenceGone {
		t.Fatalf("session end older than the resume ended the session: %#v", session)
	}
}

func TestPresenceOnlySessionStartKeepsRunningTurnAuthorityAndActivityClock(t *testing.T) {
	t.Parallel()

	store := registry.NewJournal(filepath.Join(t.TempDir(), "sessions.json"), behaviorRules{})
	ctx := context.Background()
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	identity := registry.ObservationIdentity{SessionID: "compacting-session"}
	process := &registry.ProcessIdentity{PID: 86, StartIdentity: "boot:86"}
	reporter := registry.Reporter{Integration: "primary-extension"}
	start := registry.NativeLifecycleStart
	live := registry.PresenceLive
	running := registry.ActivityRunning

	if _, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("primary"),
			At:      at,
			Subject: identity,
			Evidence: &registry.Report{
				Reporter: reporter,
				Event:    "UserPromptSubmit",
				Activity: &running,
				Process:  process,
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("primary"),
			At:      at.Add(time.Second),
			Subject: identity,
			Evidence: &registry.Report{
				Reporter: reporter,
				Event:    "PreCompact",
				Activity: &running,
				Process:  process,
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	// Automatic compaction fires SessionStart with source "compact" inside the
	// running turn; generated hooks report it as a presence claim alone.
	session, err := store.Observe(
		ctx,
		registry.Observation{
			Harness: registry.Harness("primary"),
			At:      at.Add(2 * time.Second),
			Subject: identity,
			Evidence: &registry.Report{
				Reporter:  reporter,
				Event:     "SessionStart",
				Lifecycle: &start,
				Claim:     &live,
				Process:   process,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	policy := (behaviorRules{}).Policy(session.Harness)
	if authority, reason := registry.ActivityAuthority(
		session,
		policy,
		at.Add(3*time.Second),
	); authority != registry.AuthorityHook ||
		reason != "matching_live_process_report" {
		t.Errorf(
			"activity authority = %s (%s), want hook (matching_live_process_report)",
			authority,
			reason,
		)
	}

	session, err = store.Observe(
		ctx,
		registry.Observation{
			Harness: session.Harness,
			At:      at.Add(3 * time.Second),
			Subject: identity,
			Evidence: &registry.Reading{
				Activity:  registry.ActivityUnknown,
				Authority: registry.AuthorityScreen,
				Reason:    "screen_not_in_supported_multiplexer",
				Process:   *process,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if session.Presence() != registry.PresenceLive || session.Activity() == nil ||
		*session.Activity() != registry.ActivityRunning {
		t.Fatalf(
			"session state = presence:%s activity:%v, want live/running",
			session.Presence(),
			session.Activity(),
		)
	}

	if !session.ActivityChangedAt.Equal(at) {
		t.Fatalf("ActivityChangedAt = %s, want turn start %s", session.ActivityChangedAt, at)
	}
}

func reducerProcess(pid int) registry.ProcessIdentity {
	return registry.ProcessIdentity{
		PID:            pid,
		PPID:           1,
		ProcessGroupID: pid,
		StartIdentity:  "boot:" + strconv.Itoa(pid),
		Executable:     "/usr/bin/primary",
	}
}

func nativeReport(
	sessionID string,
	at time.Time,
	process *registry.ProcessIdentity,
	activity registry.Activity,
) registry.Observation {
	return registry.Observation{
		Harness: registry.Harness("primary"),
		At:      at,
		Subject: registry.ObservationIdentity{SessionID: sessionID},
		Evidence: &registry.Report{
			Reporter: registry.Reporter{Integration: "primary-extension"},
			Event:    "turn",
			Activity: &activity,
			Process:  process,
		},
	}
}

func processSighting(
	at time.Time,
	process registry.ProcessIdentity,
	present bool,
) registry.Observation {
	return registry.Observation{
		Harness:  registry.Harness("primary"),
		At:       at,
		Evidence: &registry.Sighting{Process: process, Present: present},
	}
}

func applyObservations(
	t *testing.T,
	state registry.State,
	receivedAt time.Time,
	observations ...registry.Observation,
) registry.State {
	t.Helper()

	next, _, err := registry.NewReducer(behaviorRules{}).Apply(state, observations, receivedAt)
	if err != nil {
		t.Fatalf("apply at %s: %v", receivedAt.Format(time.TimeOnly), err)
	}

	return next
}

func sessionWithProcess(t *testing.T, state registry.State, pid int) registry.Session {
	t.Helper()

	for _, session := range state.Sessions {
		if session.Process != nil && session.Process.PID == pid &&
			session.Presence() != registry.PresenceGone {
			return session
		}
	}

	t.Fatalf(
		"no session that is not gone has process %d; sessions: %s",
		pid,
		describeSessions(state),
	)

	return registry.Session{}
}

func describeSessions(state registry.State) string {
	descriptions := make([]string, 0, len(state.Sessions))
	for _, session := range state.Sessions {
		pid := 0
		if session.Process != nil {
			pid = session.Process.PID
		}

		descriptions = append(
			descriptions,
			fmt.Sprintf("{id %q pid %d %s}", session.SessionID, pid, session.Presence()),
		)
	}

	slices.Sort(descriptions)

	return strings.Join(descriptions, " ")
}

func sessionWithID(t *testing.T, state registry.State, sessionID string) registry.Session {
	t.Helper()

	for _, session := range state.Sessions {
		if session.SessionID == sessionID {
			return session
		}
	}

	t.Fatalf("no session has id %q; sessions: %s", sessionID, describeSessions(state))

	return registry.Session{}
}

func TestLateNativeEndNeverLeavesSessionLive(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	process := reducerProcess(100)
	state := registry.State{Sessions: map[string]registry.Session{}}

	state = applyObservations(
		t,
		state,
		base,
		nativeReport("ended", base, &process, registry.ActivityRunning),
	)
	sightedAt := base.Add(10 * time.Second)
	state = applyObservations(t, state, sightedAt, processSighting(sightedAt, process, true))

	end := registry.NativeLifecycleEnd
	lateEnd := registry.Observation{
		Harness: registry.Harness("primary"),
		At:      base.Add(5 * time.Second),
		Subject: registry.ObservationIdentity{SessionID: "ended"},
		Evidence: &registry.Report{
			Reporter:  registry.Reporter{Integration: "primary-extension"},
			Event:     "session_end",
			Lifecycle: &end,
			Process:   &process,
		},
	}

	next, _, err := registry.NewReducer(behaviorRules{}).
		Apply(state, []registry.Observation{lateEnd}, base.Add(11*time.Second))
	if err != nil {
		// Rejecting the late end whole also keeps stored evidence and presence consistent.
		next = state
	}

	session := sessionWithID(t, next, "ended")
	ended := session.Observations.Native != nil && session.Observations.Native.Lifecycle != nil &&
		*session.Observations.Native.Lifecycle == registry.NativeLifecycleEnd

	if ended && session.Presence() != registry.PresenceGone {
		t.Fatalf("session stores a native end but is %s with activity %v, want gone",
			session.Presence(), registry.ActivityValue(session.Activity()))
	}
}

func TestResumeFromNewProcessBeforeGoneScanRevivesSession(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	oldProcess, newProcess := reducerProcess(100), reducerProcess(200)
	state := registry.State{Sessions: map[string]registry.Session{}}

	state = applyObservations(
		t,
		state,
		base,
		nativeReport("resumed", base, &oldProcess, registry.ActivityIdle),
	)

	// The observer notices the old process exit and the new process at the same scan.
	scan := base.Add(10 * time.Second)
	state = applyObservations(
		t,
		state,
		scan,
		processSighting(scan, oldProcess, false),
		processSighting(scan, newProcess, true),
	)

	resume := nativeReport("resumed", base.Add(9*time.Second), &newProcess, registry.ActivityIdle)
	lifecycle := registry.NativeLifecycleResume
	resume.Report().Lifecycle = &lifecycle
	state = applyObservations(t, state, scan.Add(time.Second), resume)

	session := sessionWithProcess(t, state, newProcess.PID)
	if session.SessionID != "resumed" || session.Presence() != registry.PresenceLive {
		t.Fatalf(
			"new process session = id %q presence %s, want id resumed presence live",
			session.SessionID,
			session.Presence(),
		)
	}
}

func TestOutOfOrderObservationDoesNotBlockRestOfBatch(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	known, started := reducerProcess(100), reducerProcess(300)
	state := registry.State{Sessions: map[string]registry.Session{}}

	state = applyObservations(t, state, base, processSighting(base, known, true))

	// The wall clock stepped back an hour before the next observer scan.
	stepped := base.Add(-time.Hour)
	state = applyObservations(
		t,
		state,
		stepped,
		processSighting(stepped, started, true),
		processSighting(stepped, known, false),
	)

	if session := sessionWithProcess(
		t,
		state,
		started.PID,
	); session.Presence() != registry.PresenceLive {
		t.Fatalf("new process presence = %s, want live", session.Presence())
	}
}

func TestProcessExitEndsSessionAfterFutureDatedReport(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	process := reducerProcess(100)
	state := registry.State{Sessions: map[string]registry.Session{}}

	state = applyObservations(t, state, base, processSighting(base, process, true))
	// A hook whose clock runs four minutes ahead.
	state = applyObservations(
		t,
		state,
		base,
		nativeReport("skewed", base.Add(4*time.Minute), &process, registry.ActivityRunning),
	)
	state = applyObservations(
		t,
		state,
		base.Add(2*time.Second),
		processSighting(base.Add(2*time.Second), process, false),
	)

	if session := sessionWithID(t, state, "skewed"); session.Presence() != registry.PresenceGone {
		t.Fatalf("session after its process exited: presence %s activity %v, want gone",
			session.Presence(), registry.ActivityValue(session.Activity()))
	}
}

func TestSurvivingProcessReclaimsSessionAfterDuplicateResumeExits(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	original, duplicate := reducerProcess(100), reducerProcess(200)
	state := registry.State{Sessions: map[string]registry.Session{}}

	state = applyObservations(
		t,
		state,
		base,
		nativeReport("shared", base, &original, registry.ActivityIdle),
	)

	resumed := base.Add(time.Minute)
	resume := nativeReport("shared", resumed, &duplicate, registry.ActivityIdle)
	lifecycle := registry.NativeLifecycleResume
	resume.Report().Lifecycle = &lifecycle
	state = applyObservations(t, state, resumed, resume)

	during := resumed.Add(time.Minute)
	state = applyObservations(
		t,
		state,
		during,
		processSighting(during, original, true),
		nativeReport("shared", during, &original, registry.ActivityRunning),
	)

	if session := sessionWithID(t, state, "shared"); session.Process == nil ||
		!session.Process.Equal(duplicate) {
		t.Fatalf(
			"session moved back to the original while the duplicate runs: %#v",
			session.Process,
		)
	}

	exited := during.Add(time.Minute)
	state = applyObservations(t, state, exited, processSighting(exited, duplicate, false))

	after := exited.Add(time.Minute)
	state = applyObservations(
		t,
		state,
		after,
		nativeReport("shared", after, &original, registry.ActivityRunning),
	)

	live := 0

	for _, session := range state.Sessions {
		if session.Presence() == registry.PresenceLive {
			live++
		}
	}

	session := sessionWithProcess(t, state, original.PID)
	if live != 1 || session.SessionID != "shared" ||
		session.Activity() == nil || *session.Activity() != registry.ActivityRunning {
		t.Fatalf("sessions after the duplicate exited = %s", describeSessions(state))
	}
}

func TestLaterResumeCommandReplacesEarlierOne(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	process := reducerProcess(100)
	first := nativeReport("changing", base, &process, registry.ActivityIdle)
	first.Report().Listing = &registry.Listing{
		ResumeCommand: []string{"primary", "--resume", "changing"},
	}
	second := nativeReport("changing", base.Add(time.Second), &process, registry.ActivityRunning)
	second.Report().Listing = &registry.Listing{
		ResumeCommand: []string{"env", "MODE=1", "primary", "--resume", "changing"},
	}
	third := nativeReport("changing", base.Add(2*time.Second), &process, registry.ActivityIdle)

	state := registry.State{Sessions: map[string]registry.Session{}}
	state = applyObservations(t, state, base.Add(3*time.Second), first, second, third)

	want := []string{"env", "MODE=1", "primary", "--resume", "changing"}
	if got := sessionWithID(t, state, "changing").ResumeCommand; !slices.Equal(got, want) {
		t.Fatalf("ResumeCommand = %q, want %q", got, want)
	}
}

func TestLateUnsequencedStartDoesNotOverwriteRunningTurn(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	process := reducerProcess(200)
	live := registry.PresenceLive
	idle := registry.ActivityIdle
	running := registry.ActivityRunning
	start := registry.NativeLifecycleStart
	resume := registry.NativeLifecycleResume

	hook := func(
		at time.Time,
		event string,
		lifecycle *registry.NativeLifecycle,
		activity *registry.Activity,
		proc *registry.ProcessIdentity,
	) registry.Observation {
		return registry.Observation{
			Harness: registry.Harness("jcode"),
			At:      at,
			Subject: registry.ObservationIdentity{SessionID: "raced"},
			Evidence: &registry.Report{
				Reporter:  registry.Reporter{Integration: "jcode-hook"},
				Event:     event,
				Lifecycle: lifecycle,
				Claim:     &live,
				Activity:  activity,
				Process:   proc,
			},
		}
	}

	t.Run("initial_start", func(t *testing.T) {
		t.Parallel()

		state := registry.State{Sessions: map[string]registry.Session{}}
		state = applyObservations(
			t,
			state,
			base.Add(time.Second),
			hook(base, "turn_start", nil, &running, &process),
			hook(base.Add(10*time.Millisecond), "session_start", &start, &idle, &process),
		)

		session := sessionWithID(t, state, "raced")
		if session.Activity() == nil || *session.Activity() != registry.ActivityRunning ||
			session.Observations.Native == nil ||
			session.Observations.Native.Event != "turn_start" {
			t.Fatalf("late session_start overwrote running turn: %#v", session)
		}
	})

	t.Run("resumed_process", func(t *testing.T) {
		t.Parallel()

		end := registry.NativeLifecycleEnd
		gone := registry.PresenceGone
		resumed := reducerProcess(201)

		endObs := registry.Observation{
			Harness: registry.Harness("jcode"),
			At:      base.Add(time.Second),
			Subject: registry.ObservationIdentity{SessionID: "raced"},
			Evidence: &registry.Report{
				Reporter:  registry.Reporter{Integration: "jcode-hook"},
				Event:     "session_end",
				Lifecycle: &end,
				Claim:     &gone,
				Process:   &process,
			},
		}

		state := registry.State{Sessions: map[string]registry.Session{}}
		state = applyObservations(
			t,
			state,
			base.Add(2*time.Second),
			hook(base, "session_start", &start, &idle, &process),
			endObs,
			hook(base.Add(1500*time.Millisecond), "turn_start", nil, &running, &resumed),
			hook(base.Add(1510*time.Millisecond), "session_start", &resume, &idle, &resumed),
		)

		session := sessionWithID(t, state, "raced")
		if session.Activity() == nil || *session.Activity() != registry.ActivityRunning ||
			session.Observations.Native == nil ||
			session.Observations.Native.Event != "turn_start" {
			t.Fatalf("late resumed session_start overwrote running turn: %#v", session)
		}
	})
}
