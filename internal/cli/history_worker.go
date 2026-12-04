package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	historyRefreshDebounce = 15 * time.Second
	historyWorkerMaxProcs  = "2"
	historyWorkerMemLimit  = "128MiB"
)

var errHistoryRefreshRunning = errors.New("history refresh already running")

type historySessionState struct {
	presence registry.Presence
	activity registry.Activity
}

type historyRefreshQueue struct {
	mu        sync.Mutex
	full      bool
	harnesses map[registry.Harness]struct{}
	signal    chan struct{}
}

func newHistoryRefreshQueue() *historyRefreshQueue {
	return &historyRefreshQueue{
		mu:        sync.Mutex{},
		full:      false,
		harnesses: make(map[registry.Harness]struct{}),
		signal:    make(chan struct{}, 1),
	}
}

func (q *historyRefreshQueue) enqueue(full bool, harnesses []registry.Harness) {
	q.mu.Lock()
	if full || len(harnesses) == 0 {
		q.full = true
	} else if !q.full {
		for _, h := range harnesses {
			if h == "" {
				q.full = true
				break
			}

			q.harnesses[h] = struct{}{}
		}
	}
	q.mu.Unlock()

	select {
	case q.signal <- struct{}{}:
	default:
	}
}

func (q *historyRefreshQueue) take() ([]registry.Harness, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.full {
		q.full = false
		clear(q.harnesses)

		return nil, true
	}

	if len(q.harnesses) == 0 {
		return nil, false
	}

	selected := slices.SortedFunc(maps.Keys(q.harnesses), cmp.Compare)
	clear(q.harnesses)

	return selected, true
}

func (app *application) runHistoryIndexer(
	ctx context.Context,
	store *registry.MemoryStore,
	quiet bool,
) error {
	return watchHistoryRefresh(
		ctx,
		store,
		historyRefreshDebounce,
		func(refreshCtx context.Context, harnesses []registry.Harness) {
			if err := app.refreshHistoryProcess(
				refreshCtx,
				harnesses,
			); err != nil && refreshCtx.Err() == nil &&
				!quiet {
				app.warnf("warning: history indexing: %s\n", sanitizeHumanText(err.Error()))
			}
		},
	)
}

func watchHistoryRefresh(
	ctx context.Context,
	store *registry.MemoryStore,
	debounce time.Duration,
	refresh func(context.Context, []registry.Harness),
) error {
	state, err := store.State(ctx, registry.Filter{})
	if err != nil {
		return historyWatchError(ctx, err)
	}

	_, _, previous := historyTransitions(state.Sessions, nil)
	workerCtx, cancel := context.WithCancel(ctx)
	queue := newHistoryRefreshQueue()

	var workers sync.WaitGroup
	workers.Go(func() {
		runHistoryRefreshWorker(workerCtx, queue, debounce, refresh)
	})

	defer func() {
		cancel()
		workers.Wait()
	}()

	queue.enqueue(true, nil)

	for {
		state, err = store.WaitForRevision(ctx, state.Revision, registry.Filter{})
		if err != nil {
			return historyWatchError(ctx, err)
		}

		var (
			changed   bool
			harnesses []registry.Harness
		)

		changed, harnesses, previous = historyTransitions(state.Sessions, previous)
		if changed {
			queue.enqueue(false, harnesses)
		}
	}
}

func runHistoryRefreshWorker(
	ctx context.Context,
	queue *historyRefreshQueue,
	debounce time.Duration,
	refresh func(context.Context, []registry.Harness),
) {
	initial := true

	for {
		select {
		case <-ctx.Done():
			return
		case <-queue.signal:
		}

		if !initial && debounce > 0 {
			if !waitHistoryDebounce(ctx, queue.signal, debounce) {
				return
			}
		}

		initial = false

		if ctx.Err() != nil {
			return
		}

		harnesses, ok := queue.take()
		if !ok {
			continue
		}

		refresh(ctx, harnesses)
	}
}

func waitHistoryDebounce(ctx context.Context, signal <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-signal:
			timer.Reset(delay)
		case <-timer.C:
			return true
		}
	}
}

func historyWatchError(ctx context.Context, err error) error {
	select {
	case <-ctx.Done():
		return nil
	default:
		return fmt.Errorf("watch sessions for history indexing: %w", err)
	}
}

func historyTransitions(
	sessions []registry.Session,
	previous map[string]historySessionState,
) (bool, []registry.Harness, map[string]historySessionState) {
	current := make(map[string]historySessionState, len(sessions))
	changed := false

	var (
		harnesses []registry.Harness
		seen      map[registry.Harness]struct{}
	)

	for _, session := range sessions {
		state := historySessionState{presence: session.Presence(), activity: ""}
		if activity := session.Activity(); activity != nil {
			state.activity = *activity
		}

		current[session.ID] = state

		before := previous[session.ID]
		if state.presence == registry.PresenceGone && before.presence != registry.PresenceGone ||
			state.presence != registry.PresenceGone && state.activity == registry.ActivityIdle &&
				state != before {
			changed = true

			if seen == nil {
				seen = make(map[registry.Harness]struct{})
			}

			if _, ok := seen[session.Harness]; !ok {
				seen[session.Harness] = struct{}{}
				harnesses = append(harnesses, session.Harness)
			}
		}
	}

	return changed, harnesses, current
}

func refreshSkippedHistory(result history.Result, refresh func() error) {
	if result.IndexUnavailable {
		return
	}

	for _, source := range result.Refresh {
		if source.Skipped > 0 {
			// Cache warming must not change search output or its exit status.
			_ = refresh()
			return
		}
	}
}

func startHistoryRefresh(ctx context.Context, sources []history.Source) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find history refresh executable: %w", err)
	}

	args := historyRefreshArgs(nil)
	for _, source := range sources {
		args = append(args, "--source", string(source.Harness)+"="+source.Path)
	}

	return startDetachedHistoryCommand(
		exec.CommandContext(context.WithoutCancel(ctx), executable, args...),
	)
}

func historyRefreshArgs(harnesses []registry.Harness) []string {
	args := []string{"--no-config", "--json", "manage", "history", "refresh"}

	if len(harnesses) > 0 {
		names := make([]string, len(harnesses))
		for i, h := range harnesses {
			names[i] = string(h)
		}

		args = append(args, "--harness", strings.Join(names, ","))
	}

	return args
}

func startDetachedHistoryCommand(command *exec.Cmd) error {
	if err := detachHistoryCommand(command); err != nil {
		return err
	}

	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open history refresh streams: %w", err)
	}

	defer func() { _ = null.Close() }()

	command.Stdin, command.Stdout, command.Stderr = null, null, null
	if err := startHistoryCommand(command); err != nil {
		return err
	}

	if err := command.Process.Release(); err != nil {
		return fmt.Errorf("release detached history refresh: %w", err)
	}

	return nil
}

func (app *application) refreshHistoryProcess(
	ctx context.Context,
	harnesses []registry.Harness,
) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find history refresh executable: %w", err)
	}

	args := historyRefreshArgs(harnesses)

	var stderr bytes.Buffer
	if err := runHistoryCommand(ctx, executable, args, io.Discard, &stderr); err != nil {
		return fmt.Errorf("refresh history: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return nil
}

func runHistoryCommand(
	ctx context.Context,
	executable string,
	args []string,
	stdout io.Writer, stderr io.Writer,
) error {
	command := exec.CommandContext(ctx, executable, args...)

	command.Stdout, command.Stderr = stdout, stderr
	if err := startHistoryCommand(command); err != nil {
		return err
	}

	if err := command.Wait(); err != nil {
		return fmt.Errorf("wait for history refresh: %w", err)
	}

	return nil
}

func startHistoryCommand(command *exec.Cmd) error {
	env := append(command.Environ(), processinfo.ChildRoleEnv+"=history-refresh")
	if !hasEnvVar(env, "GOMAXPROCS") {
		env = append(env, "GOMAXPROCS="+historyWorkerMaxProcs)
	}

	if !hasEnvVar(env, "GOMEMLIMIT") {
		env = append(env, "GOMEMLIMIT="+historyWorkerMemLimit)
	}

	command.Env = env

	started := make(chan struct{})

	var startErr error

	go func() {
		// Exiting while locked discards the lowered-priority thread.
		runtime.LockOSThread()

		defer close(started)

		startErr = setHistoryPriority()
		if startErr == nil {
			startErr = command.Start()
		}
	}()

	<-started

	if startErr != nil {
		return fmt.Errorf("start history refresh: %w", startErr)
	}

	return nil
}

func hasEnvVar(env []string, key string) bool {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}

	return false
}
