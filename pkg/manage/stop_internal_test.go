package manage

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
)

var errTestSignal = errors.New("signal failed")

type recordedSignal struct {
	pid int
	sig os.Signal
}

type recordedKeys struct {
	server string
	pane   string
	keys   []string
}

type recordingStopSignaler struct {
	validation  stopTargetValidation
	validateErr error
	validate    func(registry.Session, stopTarget) (stopTargetValidation, error)
	validated   []string
	sendErr     error
	pids        []int
	signals     []recordedSignal
	panes       []string
	servers     []string
	keys        []recordedKeys
	alive       func(registry.Session) (bool, error)
}

func (signaler *recordingStopSignaler) ValidateStopTarget(
	_ context.Context,
	session registry.Session,
	target stopTarget,
) (stopTargetValidation, error) {
	signaler.validated = append(signaler.validated, session.ID)
	if signaler.validate != nil {
		return signaler.validate(session, target)
	}

	return signaler.validation, signaler.validateErr
}

func (signaler *recordingStopSignaler) SendMultiplexerKeys(
	_ context.Context,
	_ registry.MultiplexerKind,
	serverIdentity string,
	paneID string,
	keys ...string,
) error {
	signaler.servers = append(signaler.servers, serverIdentity)
	signaler.panes = append(signaler.panes, paneID)
	signaler.keys = append(signaler.keys, recordedKeys{
		server: serverIdentity,
		pane:   paneID,
		keys:   slices.Clone(keys),
	})

	return signaler.sendErr
}

func (signaler *recordingStopSignaler) SendProcessSignal(pid int, sig os.Signal) error {
	signaler.pids = append(signaler.pids, pid)
	signaler.signals = append(signaler.signals, recordedSignal{pid: pid, sig: sig})

	return signaler.sendErr
}

func (signaler *recordingStopSignaler) ProcessAlive(
	_ context.Context,
	session registry.Session,
) (bool, error) {
	if signaler.alive != nil {
		return signaler.alive(session)
	}

	return false, nil
}

func liveSessionForStop(id string, harness registry.Harness) registry.Session {
	return registry.Session{
		ID:      id,
		Harness: harness,
		Liveness: registry.NewLiveness(
			registry.PresenceLive,
			registry.ActivityValue(nil),
			nil,
			time.Time{},
			"",
		),
	}
}

func TestStopRevalidatesInterpretedHarness(t *testing.T) {
	script := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(script, []byte("printf ready; read line\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", script)

	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = input.Close()
		_ = cmd.Wait()
	})

	var ready [len("ready")]byte
	if _, err := io.ReadFull(output, ready[:]); err != nil {
		t.Fatalf("wait for interpreted process: %v", err)
	}

	proc, found, err := processinfo.Lookup(t.Context(), cmd.Process.Pid)
	if err != nil || !found {
		t.Fatalf("find interpreted process: found=%t, error=%v", found, err)
	}

	id, ok := adapters.ResolveProcess(proc)
	if !ok {
		t.Fatalf("discovery rejected interpreted process: %+v", proc)
	}

	session := registry.Session{Harness: id, Process: &registry.ProcessIdentity{
		PID: proc.PID, StartIdentity: proc.StartIdentity,
	}}

	validation, err := revalidateProcess(t.Context(), session)
	if err != nil || !validation.OK {
		t.Fatalf("stop rejected discovered process: %+v, %v", validation, err)
	}
}

func TestStopSessionsStopsUniqueValidatedLiveTargets(t *testing.T) {
	t.Parallel()

	signaler := &recordingStopSignaler{validation: stopTargetValidation{OK: true}}
	sA := liveSessionForStop("a", registry.Harness("codex"))
	sA.Process = &registry.ProcessIdentity{PID: 101}
	sB := liveSessionForStop("b", registry.Harness("codex"))
	sB.Location = registry.Location{
		Kind:     registry.MultiplexerTmux,
		ServerID: "-L:custom",
		PaneID:   "%2",
	}
	sC := liveSessionForStop("c", registry.Harness("codex"))
	sC.Process = &registry.ProcessIdentity{PID: 101}
	sD := registry.Session{
		ID:      "d",
		Harness: registry.Harness("codex"),
		Process: &registry.ProcessIdentity{PID: 202},
		Liveness: registry.NewLiveness(
			registry.PresenceGone,
			registry.ActivityValue(nil),
			nil,
			time.Time{},
			"",
		),
	}
	sE := liveSessionForStop("e", registry.Harness("codex"))
	sE.Location = registry.Location{
		Kind:     registry.MultiplexerTmux,
		ServerID: "-L:other",
		PaneID:   "%2",
	}

	result, err := StopSessions(
		t.Context(),
		[]registry.Session{sA, sB, sC, sD, sE},
		StopOptions{signaler: signaler, PollInterval: time.Millisecond},
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.Stoppable != 3 || result.Stopped != 3 || result.Skipped != 2 || result.Failed != 0 {
		t.Fatalf("stop result = %+v", result)
	}

	if !slices.Equal(signaler.pids, []int{101}) ||
		!slices.Equal(signaler.panes, []string{"%2", "%2"}) ||
		!slices.Equal(signaler.servers, []string{"-L:custom", "-L:other"}) {
		t.Fatalf(
			"signals: pids=%v panes=%v servers=%v",
			signaler.pids,
			signaler.panes,
			signaler.servers,
		)
	}
}

func TestStopSessionsSendsSecondCtrlCForDoubleCtrlCHarnessAndStopsEarlyIfExited(t *testing.T) {
	t.Parallel()

	t.Run("sends second C-c when still alive after first", func(t *testing.T) {
		t.Parallel()

		signaler := &recordingStopSignaler{validation: stopTargetValidation{OK: true}}
		signaler.alive = func(registry.Session) (bool, error) {
			return len(signaler.keys) < 2, nil
		}

		session := liveSessionForStop("claude-1", registry.Harness("claude"))
		session.Location = registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/s",
			PaneID:   "%1",
		}
		session.Process = &registry.ProcessIdentity{
			PID:           500,
			StartIdentity: "boot:500",
			Foreground:    true,
		}

		result, err := StopSessions(t.Context(), []registry.Session{session}, StopOptions{
			signaler:     signaler,
			PollInterval: 5 * time.Millisecond,
			Policy:       &StopPolicyOverride{ExitTimeout: 100 * time.Millisecond},
		})
		if err != nil || result.Stopped != 1 || result.Failed != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}

		if len(signaler.keys) != 2 || !slices.Equal(signaler.keys[0].keys, []string{"C-c"}) ||
			!slices.Equal(signaler.keys[1].keys, []string{"C-c"}) {
			t.Fatalf("keys = %#v, want two C-c sends", signaler.keys)
		}
	})

	t.Run("stops early when process exits after first C-c", func(t *testing.T) {
		t.Parallel()

		signaler := &recordingStopSignaler{
			validation: stopTargetValidation{OK: true},
			alive:      func(registry.Session) (bool, error) { return false, nil },
		}

		session := liveSessionForStop("agy-1", registry.Harness("agy"))
		session.Location = registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/s",
			PaneID:   "%2",
		}
		session.Process = &registry.ProcessIdentity{
			PID:           501,
			StartIdentity: "boot:501",
			Foreground:    true,
		}

		result, err := StopSessions(t.Context(), []registry.Session{session}, StopOptions{
			signaler:     signaler,
			PollInterval: 5 * time.Millisecond,
			Policy:       &StopPolicyOverride{ExitTimeout: 100 * time.Millisecond},
		})
		if err != nil || result.Stopped != 1 {
			t.Fatalf("result=%+v err=%v", result, err)
		}

		if len(signaler.keys) != 1 {
			t.Fatalf("keys = %#v, want 1 send because process already exited", signaler.keys)
		}
	})
}

func TestStopSessionsSendsCtrlDForPi(t *testing.T) {
	t.Parallel()

	signaler := &recordingStopSignaler{
		validation: stopTargetValidation{OK: true},
		alive:      func(registry.Session) (bool, error) { return false, nil },
	}

	session := liveSessionForStop("pi-1", registry.Harness("pi"))
	session.Location = registry.Location{
		Kind:     registry.MultiplexerTmux,
		ServerID: "/tmp/s",
		PaneID:   "%3",
	}
	session.Process = &registry.ProcessIdentity{
		PID:           502,
		StartIdentity: "boot:502",
		Foreground:    true,
	}

	result, err := StopSessions(t.Context(), []registry.Session{session}, StopOptions{
		signaler:     signaler,
		PollInterval: 5 * time.Millisecond,
		Policy:       &StopPolicyOverride{ExitTimeout: 100 * time.Millisecond},
	})
	if err != nil || result.Stopped != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}

	if len(signaler.keys) != 1 || !slices.Equal(signaler.keys[0].keys, []string{"C-d"}) {
		t.Fatalf("keys = %#v, want single C-d", signaler.keys)
	}
}

func TestStopSessionsFallsBackToSigtermAndFailsIfStillAlive(t *testing.T) {
	t.Parallel()

	t.Run("fallback SIGTERM succeeds", func(t *testing.T) {
		t.Parallel()

		signaler := &recordingStopSignaler{validation: stopTargetValidation{OK: true}}
		signaler.alive = func(registry.Session) (bool, error) {
			return len(signaler.signals) == 0, nil
		}

		session := liveSessionForStop("codex-1", registry.Harness("codex"))
		session.Location = registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/s",
			PaneID:   "%4",
		}
		session.Process = &registry.ProcessIdentity{
			PID:           601,
			StartIdentity: "boot:601",
			Foreground:    true,
		}

		result, err := StopSessions(t.Context(), []registry.Session{session}, StopOptions{
			signaler:     signaler,
			PollInterval: 5 * time.Millisecond,
			Policy:       &StopPolicyOverride{ExitTimeout: 25 * time.Millisecond},
		})
		if err != nil || result.Stopped != 1 || result.Failed != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}

		if len(signaler.signals) != 1 || signaler.signals[0].sig != syscall.SIGTERM ||
			signaler.signals[0].pid != 601 {
			t.Fatalf("fallback signals = %#v, want SIGTERM to 601", signaler.signals)
		}
	})

	t.Run("process ignores keys and SIGTERM reports failure", func(t *testing.T) {
		t.Parallel()

		signaler := &recordingStopSignaler{
			validation: stopTargetValidation{OK: true},
			alive:      func(registry.Session) (bool, error) { return true, nil },
		}

		session := liveSessionForStop("codex-stuck", registry.Harness("codex"))
		session.Location = registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/s",
			PaneID:   "%5",
		}
		session.Process = &registry.ProcessIdentity{
			PID:           602,
			StartIdentity: "boot:602",
			Foreground:    true,
		}

		result, err := StopSessions(t.Context(), []registry.Session{session}, StopOptions{
			signaler:     signaler,
			PollInterval: 5 * time.Millisecond,
			Policy:       &StopPolicyOverride{ExitTimeout: 25 * time.Millisecond},
		})
		if !errors.Is(err, ErrStopFailed) || result.Failed != 1 || result.Stopped != 0 {
			t.Fatalf("result=%+v err=%v, want ErrStopFailed", result, err)
		}

		if len(result.Results) != 1 || result.Results[0].Status != "failed" ||
			result.Results[0].Error != ErrProcessDidNotExit.Error() {
			t.Fatalf("entry = %+v", result.Results)
		}
	})
}

func TestTmuxStopTargetValidationChecksEveryServer(t *testing.T) {
	t.Parallel()

	session := registry.Session{
		Location: registry.Location{
			Kind:     registry.MultiplexerTmux,
			ServerID: "/tmp/correct",
			PaneID:   "%1",
			PanePID:  42,
		},
	}

	panes := []mux.Pane{
		{
			Location: registry.Location{
				Kind:     registry.MultiplexerTmux,
				ServerID: "/tmp/wrong",
				PaneID:   "%1",
				PanePID:  41,
			},
		},
		{
			Location: registry.Location{
				Kind:     registry.MultiplexerTmux,
				ServerID: "/tmp/correct",
				PaneID:   "%1",
				PanePID:  42,
			},
		},
	}
	if validation := paneStopTargetValidation(session, panes); !validation.OK {
		t.Fatalf("matching pane on later server was rejected: %#v", validation)
	}
}

func TestTmuxStopTargetRejectsMissingStoredServerIdentity(t *testing.T) {
	t.Parallel()

	session := registry.Session{
		Location: registry.Location{Kind: registry.MultiplexerTmux, PaneID: "%1", PanePID: 42},
	}

	panes := []mux.Pane{
		{
			Location: registry.Location{
				Kind:     registry.MultiplexerTmux,
				ServerID: "-L:custom",
				PaneID:   "%1",
				PanePID:  42,
			},
		},
	}
	if validation := paneStopTargetValidation(session, panes); validation.OK {
		t.Fatalf("missing stored server identity approved a custom-server pane: %#v", validation)
	}

	if target, ok := stopTargetForSession(session); ok {
		t.Fatalf("missing server identity produced unsafe target: %#v", target)
	}

	session.Process = &registry.ProcessIdentity{PID: 42, StartIdentity: "boot:42"}

	target, ok := stopTargetForSession(session)
	if !ok || target.Method != "pid-interrupt" || target.PID != 42 {
		t.Fatalf("missing server identity did not fall back to process: %#v, %t", target, ok)
	}
}

func TestStopTargetSkipsSharedHarnessProcess(t *testing.T) {
	t.Parallel()

	rules := adapters.Rules{}
	process := &registry.ProcessIdentity{PID: 42, StartIdentity: "boot:42"}

	for _, id := range adapters.Harnesses() {
		session := registry.Session{Harness: id, Process: process}
		target, ok := stopTargetForSession(session)

		if rules.Policy(id).ExclusiveProcess {
			if !ok || target.Method != "pid-interrupt" || target.PID != 42 {
				t.Errorf("%s: exclusive process target = %#v, %t", id, target, ok)
			}

			continue
		}

		if ok {
			t.Errorf("%s: shared process produced stop target %#v", id, target)
		}
	}
}

func TestTmuxStopTargetRejectsBackgroundAgent(t *testing.T) {
	t.Parallel()

	loc := registry.Location{
		Kind:      registry.MultiplexerTmux,
		ServerID:  "/tmp/aht-test.sock",
		PaneID:    "%3",
		PanePID:   200,
		SessionID: "$1",
		WindowID:  "@1",
	}
	session := liveSessionForStop("bg", registry.Harness("codex"))
	session.Location = loc
	session.Process = &registry.ProcessIdentity{
		PID:           201,
		StartIdentity: "agent-201",
		Foreground:    false,
	}

	target, ok := stopTargetForSession(session)
	if !ok || target.Method != "tmux-interrupt" {
		t.Fatalf("unexpected target: %#v", target)
	}

	result := paneStopTargetValidation(session, []mux.Pane{{Location: loc}})
	if result.OK {
		t.Fatal(
			"unchanged shell pane accepted tmux interrupt even though tracked agent was not foreground",
		)
	}
}

func TestStopSessionsValidatesBeforeDeduplicating(t *testing.T) {
	t.Parallel()

	signaler := &recordingStopSignaler{
		validate: func(session registry.Session, _ stopTarget) (stopTargetValidation, error) {
			if session.ID == "a-stale" {
				return stopTargetValidation{Reason: "process identity changed"}, nil
			}

			return stopTargetValidation{OK: true}, nil
		},
	}
	s1 := liveSessionForStop("a-stale", registry.Harness("codex"))
	s1.Process = &registry.ProcessIdentity{PID: 101}
	s2 := liveSessionForStop("b-current", registry.Harness("codex"))
	s2.Process = &registry.ProcessIdentity{PID: 101}

	result, err := StopSessions(
		t.Context(),
		[]registry.Session{s1, s2},
		StopOptions{signaler: signaler},
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.Stoppable != 1 || result.Stopped != 1 || result.Skipped != 1 ||
		!slices.Equal(signaler.pids, []int{101}) {
		t.Fatalf("validated deduplication result = %#v, signals=%#v", result, signaler.pids)
	}
}

func TestStopSessionsDryRunStillValidatesTargets(t *testing.T) {
	t.Parallel()

	signaler := &recordingStopSignaler{
		validation: stopTargetValidation{Reason: "process identity changed"},
	}
	session := liveSessionForStop("stale", registry.Harness("codex"))
	session.Process = &registry.ProcessIdentity{PID: 101}

	result, err := StopSessions(
		t.Context(),
		[]registry.Session{session},
		StopOptions{DryRun: true, signaler: signaler},
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.Stoppable != 0 || result.Skipped != 1 || len(result.Results) != 1 ||
		result.Results[0].Status != "skipped" {
		t.Fatalf("dry-run validation result = %#v", result)
	}

	if !slices.Equal(signaler.validated, []string{"stale"}) || len(signaler.pids) != 0 ||
		len(signaler.panes) != 0 {
		t.Fatalf(
			"dry-run validation/signals = validated %v pids %v panes %v",
			signaler.validated,
			signaler.pids,
			signaler.panes,
		)
	}
}

func TestStopSessionsReportsSignalFailure(t *testing.T) {
	t.Parallel()

	signaler := &recordingStopSignaler{
		validation: stopTargetValidation{OK: true},
		sendErr:    errTestSignal,
	}
	session := liveSessionForStop("a", registry.Harness("codex"))
	session.Process = &registry.ProcessIdentity{PID: 101}

	result, err := StopSessions(
		t.Context(),
		[]registry.Session{session},
		StopOptions{signaler: signaler},
	)
	if !errors.Is(err, ErrStopFailed) || result.Failed != 1 || result.Stopped != 0 {
		t.Fatalf("stop failure result = %+v, err=%v", result, err)
	}
}

func TestStopTargetUsesProcessForPanesWithoutInterrupter(t *testing.T) {
	t.Parallel()

	session := registry.Session{
		Harness: registry.Harness("codex"),
		Location: registry.Location{
			Kind:     registry.MultiplexerHerdr,
			ServerID: "herdr-server",
			PaneID:   "pane-1",
		},
		Process: &registry.ProcessIdentity{PID: 42, StartIdentity: "boot:42"},
	}

	target, ok := stopTargetForSession(session)
	if !ok || target.Method != stopMethodProcess || target.PID != 42 {
		t.Fatalf("herdr pane target = %#v, %t; want process interrupt", target, ok)
	}
}
