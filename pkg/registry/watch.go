package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	defaultWatchDebounce          = 100 * time.Millisecond
	defaultWatchReconcileInterval = 30 * time.Second
)

var (
	errWatchYieldRequired      = errors.New("watch yield callback is required")
	errWatchParentNotDirectory = errors.New("store watch parent is not a directory")
)

// WatchOptions controls filtering and filesystem event coalescing. A
// non-positive Debounce uses the package default.
type WatchOptions struct {
	Filter   Filter
	Debounce time.Duration

	//exhaustruct:optional
	reconcileInterval time.Duration
}

// WatchResult is an authoritative filtered snapshot or a transient watch/read
// error. Error results retain the most recent successful snapshot, when one is
// available. Initial is true only for the first successful snapshot.
type WatchResult struct {
	Sessions  []Session
	UpdatedAt time.Time
	Initial   bool
	Err       error
}

type fileStoreWatch struct {
	store             *FileStore
	options           WatchOptions
	yield             func(WatchResult) error
	watcher           *fsnotify.Watcher
	target            string
	directory         string
	baseline          []Session
	baselineUpdatedAt time.Time
	hasBaseline       bool
}

type watchRunState struct {
	watch         *fileStoreWatch
	debounceTimer *time.Timer
	debounce      <-chan time.Time
	reconcile     <-chan time.Time
}

// Watch yields serialized snapshots until ctx is canceled or yield returns an
// error. It observes the store directory before the initial scan and watches
// its parent when possible, so atomic replacement and directory recreation
// remain visible; a periodic scan rechecks the snapshot.
func (s *FileStore) Watch(
	ctx context.Context,
	opts WatchOptions,
	yield func(WatchResult) error,
) error {
	if ctx.Err() != nil {
		return nil
	}

	if yield == nil {
		return errWatchYieldRequired
	}

	opts = normalizeFileStoreWatchOptions(opts)

	target, directory, err := fileStoreWatchTarget(s.path)
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("creating store watcher: %w", err)
	}

	defer func() { _ = watcher.Close() }()

	if err := addFileStoreWatchPaths(watcher, directory); err != nil {
		return err
	}

	watch := fileStoreWatch{
		store:             s,
		options:           opts,
		yield:             yield,
		watcher:           watcher,
		target:            target,
		directory:         directory,
		baseline:          nil,
		baselineUpdatedAt: time.Time{},
		hasBaseline:       false,
	}
	if err := watch.scan(ctx); err != nil {
		return err
	}

	return watch.run(ctx)
}

func (watch *fileStoreWatch) scan(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	default:
	}

	if err := watch.ensureDirectoryWatch(); err != nil {
		return watch.yieldError(err)
	}

	sessions, updatedAt, err := watch.store.watchSnapshot(ctx, watch.options.Filter)
	if err != nil {
		select {
		case <-ctx.Done():
			return nil
		default:
			return watch.yieldError(err)
		}
	}

	initial := !watch.hasBaseline
	unchanged := watch.hasBaseline && watchSessionsEqual(watch.baseline, sessions)
	// The fresh file snapshot is private; only callback values need cloning.
	watch.baseline = sessions
	watch.baselineUpdatedAt = updatedAt
	watch.hasBaseline = true

	if unchanged {
		return nil
	}

	result := WatchResult{
		Sessions:  cloneWatchSessions(sessions),
		UpdatedAt: updatedAt,
		Initial:   initial,
		Err:       nil,
	}
	if err := watch.yield(result); err != nil {
		return fmt.Errorf("yielding watch snapshot: %w", err)
	}

	return nil
}

func (watch *fileStoreWatch) yieldError(watchErr error) error {
	result := WatchResult{
		Sessions:  cloneWatchSessions(watch.baseline),
		UpdatedAt: watch.baselineUpdatedAt,
		Initial:   false,
		Err:       watchErr,
	}
	if err := watch.yield(result); err != nil {
		return fmt.Errorf("yielding watch error: %w", err)
	}

	return nil
}

func (watch *fileStoreWatch) run(ctx context.Context) error {
	debounceTimer := time.NewTimer(time.Hour)

	debounceTimer.Stop()
	defer debounceTimer.Stop()

	reconcile := time.NewTicker(watch.options.reconcileInterval)
	defer reconcile.Stop()

	state := watchRunState{
		watch:         watch,
		debounceTimer: debounceTimer,
		debounce:      nil,
		reconcile:     reconcile.C,
	}
	for ctx.Err() == nil {
		done, err := state.step(ctx)
		if err != nil || done {
			return err
		}
	}

	return nil
}

func (state *watchRunState) step(ctx context.Context) (bool, error) {
	select {
	case <-ctx.Done():
		return true, nil
	case event, ok := <-state.watch.watcher.Events:
		if !ok {
			return true, nil
		}

		if isFileStoreWatchDirectoryRemoval(event, state.watch.directory) {
			if err := state.watch.watcher.Remove(state.watch.directory); err != nil &&
				!errors.Is(err, fsnotify.ErrNonExistentWatch) {
				return false, state.watch.handleWatcherError(ctx, err)
			}
		}

		if isFileStoreWatchEvent(event, state.watch.target, state.watch.directory) {
			state.debounceTimer.Reset(state.watch.options.Debounce)
			state.debounce = state.debounceTimer.C
		}

		return false, nil
	case <-state.debounce:
		state.debounce = nil
		return false, state.watch.scan(ctx)
	case <-state.reconcile:
		return false, state.watch.scan(ctx)
	case watchErr, ok := <-state.watch.watcher.Errors:
		if !ok {
			return true, nil
		}

		return false, state.watch.handleWatcherError(ctx, watchErr)
	}
}

func (watch *fileStoreWatch) handleWatcherError(ctx context.Context, watchErr error) error {
	if watchErr == nil {
		return nil
	}

	if err := watch.yieldError(watchErr); err != nil {
		return err
	}

	return watch.scan(ctx)
}

func normalizeFileStoreWatchOptions(opts WatchOptions) WatchOptions {
	if opts.Debounce <= 0 {
		opts.Debounce = defaultWatchDebounce
	}

	if opts.reconcileInterval <= 0 {
		opts.reconcileInterval = defaultWatchReconcileInterval
	}

	return opts
}

func addFileStoreWatchPaths(watcher *fsnotify.Watcher, directory string) error {
	root := filepath.Dir(directory)
	if !isSystemOrTempRoot(root) {
		_ = watcher.Add(root)
	}

	return addDirectoryWatch(watcher, directory)
}

// The kqueue backend lists a directory's entries when it adds the watch and
// fails if one disappears during the listing. Listing again sees the change.
func addDirectoryWatch(watcher *fsnotify.Watcher, directory string) error {
	for {
		err := watcher.Add(directory)
		if err == nil {
			return nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("watching store directory: %w", err)
		}

		if _, statErr := os.Stat(directory); statErr != nil {
			return fmt.Errorf("watching store directory: %w", err)
		}

		// A failed listing leaves the directory registered without its entries.
		_ = watcher.Remove(directory)
	}
}

func (watch *fileStoreWatch) ensureDirectoryWatch() error {
	info, err := os.Stat(watch.directory)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("stating store watch directory: %w", err)
	}

	if !info.IsDir() {
		return fmt.Errorf("%w: %s", errWatchParentNotDirectory, watch.directory)
	}

	return addDirectoryWatch(watch.watcher, watch.directory)
}

func fileStoreWatchTarget(path string) (string, string, error) {
	target, err := filepath.Abs(path)
	if err != nil {
		return "", "", fmt.Errorf("resolving store watch target: %w", err)
	}

	directory := filepath.Dir(target)

	info, err := os.Stat(directory)
	if err != nil {
		return "", "", fmt.Errorf("stating store watch directory: %w", err)
	}

	if !info.IsDir() {
		return "", "", fmt.Errorf("%w: %s", errWatchParentNotDirectory, directory)
	}

	return filepath.Clean(target), directory, nil
}

func isFileStoreWatchEvent(event fsnotify.Event, target string, directory string) bool {
	if event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) == 0 {
		return false
	}

	path, err := filepath.Abs(event.Name)
	if err != nil {
		return false
	}

	path = filepath.Clean(path)

	return path == target || path == journalPath(target) || path == directory
}

func isFileStoreWatchDirectoryRemoval(event fsnotify.Event, directory string) bool {
	if event.Op&(fsnotify.Rename|fsnotify.Remove) == 0 {
		return false
	}

	path, err := filepath.Abs(event.Name)
	if err != nil {
		return false
	}

	return filepath.Clean(path) == directory
}

func watchSessionsEqual(left []Session, right []Session) bool {
	if len(left) != len(right) {
		return false
	}

	for index := range left {
		if !reflect.DeepEqual(left[index], right[index]) {
			return false
		}
	}

	return true
}

func cloneWatchSessions(sessions []Session) []Session {
	if sessions == nil {
		return nil
	}

	cloned := make([]Session, len(sessions))
	for index := range sessions {
		cloned[index] = cloneSessionValue(sessions[index])
	}

	return cloned
}

func (s *FileStore) watchSnapshot(
	ctx context.Context,
	filter Filter,
) ([]Session, time.Time, error) {
	snap, err := s.load(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}

	sessions := make([]Session, 0, len(snap.Sessions))
	now := s.now().UTC()

	for _, session := range snap.Sessions {
		session.SchemaVersion = StoreSchemaVersion
		session.resolveDetail(s.reducer.rules.Policy(session.Harness), now)
		sessions = append(sessions, session)
	}

	return FilterSessions(sessions, filter), snap.UpdatedAt, nil
}

func isSystemOrTempRoot(dir string) bool {
	clean := filepath.Clean(dir)
	if clean == "/" || clean == "." || clean == filepath.Dir(clean) {
		return true
	}

	temp := filepath.Clean(os.TempDir())
	if clean == temp || CanonicalPath(clean) == CanonicalPath(temp) {
		return true
	}

	if clean == "/tmp" || clean == "/var/tmp" || clean == "/private/tmp" ||
		clean == "/private/var/tmp" {
		return true
	}

	return false
}
