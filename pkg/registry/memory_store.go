package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// A command returns after its journal entry is fsynced, so the snapshot is
	// a checkpoint; a wide window bounds full rewrites under constant hook traffic.
	defaultPersistenceSettle   = 500 * time.Millisecond
	defaultPersistenceMaxDelay = 2 * time.Second
	// defaultVisiblePersistInterval spaces snapshot rewrites while visible
	// changes keep arriving; the journal already holds each of them.
	defaultVisiblePersistInterval = 30 * time.Second
	// defaultBackgroundPersistInterval bounds how long state that consumers
	// cannot see, such as refreshed evidence timestamps, stays memory-only.
	defaultBackgroundPersistInterval = time.Minute
	// defaultIdlePersistenceCheck bounds how often a completely clean store
	// checks for external fallback journal writes without taking a file lock.
	defaultIdlePersistenceCheck = 10 * time.Second
	// defaultRevisionWatchInterval bounds how often WaitForRevision rechecks
	// external fallback writes when no session has an aging activity detail.
	defaultRevisionWatchInterval = 5 * time.Second

	// DefaultTombstoneTTL is how long a MemoryStore keeps an identified gone
	// session so late native reports from the ended incarnation are rejected.
	DefaultTombstoneTTL = 10 * time.Minute
)

var _ Store = (*MemoryStore)(nil)

// StateSnapshot is an immutable, filtered view of the effective registry state.
// Revision advances only when state visible to consumers changes; observation
// heartbeats that merely refresh evidence timestamps do not advance it.
type StateSnapshot struct {
	Revision  uint64    `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
	Sessions  []Session `json:"sessions"`
}

type MemoryStoreOptions struct {
	// TombstoneTTL is how long an identified gone session stays in the registry
	// to reject late native reports from its ended incarnation. Values <= 0 use
	// DefaultTombstoneTTL. Process-only gone sessions are removed immediately.
	TombstoneTTL time.Duration
}

// MemoryStore keeps the authoritative registry in memory while retaining the
// same evidence reducer and query contract as FileStore.
//
// The registry holds current state only. A gone session with only process
// identity is removed when it goes gone; an identified gone session is removed
// once it has been gone for the tombstone TTL. Expiry runs when the store
// opens, after every command, and from RunPersistence.
type MemoryStore struct {
	//exhaustruct:optional
	stateMu sync.RWMutex
	//exhaustruct:optional
	filesMu sync.Mutex
	//exhaustruct:optional
	filesNotifyMu sync.Mutex
	//exhaustruct:optional
	filesDrained bool
	filesChanged chan struct{}

	reducer      Reducer
	path         string
	now          func() time.Time
	tombstoneTTL time.Duration
	snapshot     snapshot
	revision     uint64
	// storageRevision counts every in-memory change. visibleRevision is the
	// storageRevision of the latest consumer-visible change, and
	// unjournaledRevision of the latest one that only a snapshot can persist.
	storageRevision           uint64
	visibleRevision           uint64
	unjournaledRevision       uint64
	persistedRevision         uint64
	persistedAt               time.Time
	visiblePersistInterval    time.Duration
	backgroundPersistInterval time.Duration
	stateChanged              chan struct{}
	owner                     *storeLock
	dirty                     chan struct{}
	flush                     chan struct{}
	//exhaustruct:optional
	checkpoint checkpointFile
	// journal is the end of the journal bytes already applied to snapshot.
	//exhaustruct:optional
	journal journalPosition
	//exhaustruct:optional
	filesLocked func()
}

type checkpointFile struct {
	info     os.FileInfo
	sequence uint64
}

type journalPosition struct {
	info   os.FileInfo
	offset int64
}

// OpenMemoryStore loads path once and returns an in-memory authoritative store
// that uses DefaultTombstoneTTL.
func OpenMemoryStore(path string, rules Rules) (*MemoryStore, error) {
	return OpenMemoryStoreWithOptions(path, rules, MemoryStoreOptions{TombstoneTTL: 0})
}

// OpenMemoryStoreWithOptions loads path once, removes expired tombstones, and
// returns an in-memory authoritative store.
func OpenMemoryStoreWithOptions(
	path string,
	rules Rules,
	opts MemoryStoreOptions,
) (*MemoryStore, error) {
	ttl := opts.TombstoneTTL
	if ttl <= 0 {
		ttl = DefaultTombstoneTTL
	}

	fileStore := NewFileStore(path, rules)
	if err := registryFSFor(
		fileStore.Path(),
	).MkdirAll(filepath.Dir(fileStore.Path()), 0o700); err != nil {
		return nil, fmt.Errorf("creating state directory: %w", err)
	}

	lock, err := openStoreLock(context.Background(), storeLockPath(fileStore.Path()), nil)
	if err != nil {
		return nil, err
	}

	owner, err := openOwnerLock(ownerLockPath(fileStore.Path()))
	if err != nil {
		return nil, closeStoreLock(lock, err)
	}

	loaded, err := fileStore.loadLocked(context.Background(), lock)
	if err != nil {
		return nil, closeStoreLock(owner, err)
	}

	store := &MemoryStore{
		reducer: NewReducer(
			rules,
		),
		path:                      fileStore.Path(),
		now:                       func() time.Time { return time.Now().UTC() },
		tombstoneTTL:              ttl,
		snapshot:                  cloneRegistrySnapshot(loaded),
		revision:                  1,
		storageRevision:           1,
		visibleRevision:           1,
		unjournaledRevision:       0,
		persistedRevision:         0,
		persistedAt:               time.Time{},
		visiblePersistInterval:    defaultVisiblePersistInterval,
		backgroundPersistInterval: defaultBackgroundPersistInterval,
		stateChanged: make(
			chan struct{},
		),
		filesChanged: make(chan struct{}),
		owner:        owner,
		dirty:        make(chan struct{}, 1),
		flush:        make(chan struct{}, 1),
	}
	expireTombstones(&store.snapshot, store.now(), ttl)

	if err := store.Flush(context.Background()); err != nil {
		return nil, closeStoreLock(owner, err)
	}

	return store, nil
}

func (s *MemoryStore) Close() error {
	err := s.Flush(context.Background())

	s.filesMu.Lock()
	defer func() {
		s.filesMu.Unlock()
		s.signalFilesLocked()
	}()

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if s.owner != nil {
		err = closeStoreLock(s.owner, err)
		s.owner = nil
	}

	return err
}

// Path returns the durable snapshot path associated with the store.
func (s *MemoryStore) Path() string { return s.path }

// Observe records one observation atomically.
func (s *MemoryStore) Observe(ctx context.Context, observation Observation) (Session, error) {
	result, err := s.command(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   time.Time{},
			Observations: []Observation{observation},
			DeleteAfter:  nil,
			Reset:        false,
		},
	)
	if err != nil {
		return Session{}, err
	}

	if len(result.sessions) > 0 {
		return cloneSessionValue(result.sessions[0]), nil
	}

	if result.ended > 0 {
		return Session{}, ErrProcessEnded
	}

	s.stateMu.RLock()

	id := findMatchingSession(s.snapshot.Sessions, observation)
	if id == "" {
		id = sessionIDForObservation(observation)
	}

	session, ok := s.snapshot.Sessions[id]
	s.stateMu.RUnlock()

	if !ok {
		return Session{}, ErrSessionNotFound
	}

	session = cloneSessionValue(session)
	session.SchemaVersion = StoreSchemaVersion

	return session, nil
}

// ObserveBatch atomically reduces observations into memory and notifies state
// subscribers only when the effective consumer-visible state changes.
func (s *MemoryStore) ObserveBatch(
	ctx context.Context,
	observations []Observation,
) ([]Session, error) {
	result, err := s.command(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   time.Time{},
			Observations: observations,
			DeleteAfter:  nil,
			Reset:        false,
		},
	)
	if err != nil {
		return nil, err
	}

	saved := make([]Session, len(result.sessions))
	for index := range saved {
		saved[index] = cloneSessionValue(result.sessions[index])
	}

	return saved, nil
}

// List returns a defensive copy of all sessions matching filter.
func (s *MemoryStore) List(ctx context.Context, filter Filter) ([]Session, error) {
	state, err := s.State(ctx, filter)
	if err != nil {
		return nil, err
	}

	return state.Sessions, nil
}

// Get returns a defensive copy of one session.
func (s *MemoryStore) Get(ctx context.Context, id string) (Session, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, fmt.Errorf("checking context: %w", err)
	}

	unlock, err := s.lockCurrent(ctx)
	if err != nil {
		return Session{}, err
	}

	session, ok := s.snapshot.Sessions[id]

	unlock()

	if !ok {
		return Session{}, ErrSessionNotFound
	}

	session = cloneSessionValue(session)
	session.SchemaVersion = StoreSchemaVersion

	return session, nil
}

// Summary returns multiplexer-session summaries computed from one in-memory snapshot.
func (s *MemoryStore) Summary(ctx context.Context, filter Filter) ([]Summary, error) {
	return s.SummaryWithOptions(
		ctx,
		filter,
		SummaryOptions{GroupBy: SummaryGroupByMultiplexerSession},
	)
}

// SummaryWithOptions returns summaries computed from one in-memory snapshot with options.
func (s *MemoryStore) SummaryWithOptions(
	ctx context.Context,
	filter Filter,
	opts SummaryOptions,
) ([]Summary, error) {
	if opts.GroupBy != "" && !opts.GroupBy.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedGroupBy, opts.GroupBy)
	}

	sessions, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	return SummariesWithOptions(sessions, opts), nil
}

// GC removes expired gone-session tombstones from memory.
func (s *MemoryStore) GC(ctx context.Context, deleteAfter time.Duration) (GCResult, error) {
	result, err := s.command(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   time.Time{},
			Observations: nil,
			DeleteAfter:  &deleteAfter,
			Reset:        false,
		},
	)

	return result.gc, err
}

func (s *MemoryStore) Revision() uint64 {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()

	return s.revision
}

// State returns the latest effective state and its monotonic revision.
func (s *MemoryStore) State(ctx context.Context, filter Filter) (StateSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return StateSnapshot{}, fmt.Errorf("checking context: %w", err)
	}

	unlock, err := s.lockCurrent(ctx)
	if err != nil {
		return StateSnapshot{}, err
	}

	state := s.stateLocked(filter)

	unlock()

	return state, nil
}

// WaitForRevision blocks until a state revision newer than after is available.
func (s *MemoryStore) WaitForRevision(
	ctx context.Context,
	after uint64,
	filter Filter,
) (StateSnapshot, error) {
	var timer *time.Timer
	defer stopTimer(&timer)

	for {
		if err := ctx.Err(); err != nil {
			return StateSnapshot{}, fmt.Errorf("waiting for registry revision: %w", err)
		}

		state, changed, delay, ready, err := s.pollRevision(ctx, after, filter)
		if err != nil {
			return StateSnapshot{}, err
		}

		if ready {
			return state, nil
		}

		if err := waitRevisionSignal(ctx, changed, &timer, delay); err != nil {
			return StateSnapshot{}, err
		}
	}
}

// Flush atomically persists the latest in-memory snapshot, including state
// that is not visible to consumers.
func (s *MemoryStore) Flush(ctx context.Context) error {
	return s.persist(ctx, true)
}

func (s *MemoryStore) Reset(ctx context.Context) (ResetResult, error) {
	result, err := s.command(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   time.Time{},
			Observations: nil,
			DeleteAfter:  nil,
			Reset:        true,
		},
	)
	if err != nil {
		return ResetResult{}, err
	}

	return result.reset, nil
}

// RunPersistence writes consumer-visible changes as durable atomic snapshots
// at most once per visible interval and expires tombstones. Evidence-only
// refreshes are not written promptly; non-report refreshes, such as observer
// heartbeats, are not journaled either. They are persisted with the next
// snapshot, on a slow background interval, or on shutdown. The caller owns this
// loop and must cancel ctx before discarding the store.
func (s *MemoryStore) RunPersistence(ctx context.Context) error {
	var timer *time.Timer
	defer stopTimer(&timer)

	for {
		wokeDirty, done := s.waitPersistenceEvent(ctx, &timer)
		if done {
			return s.flushOnShutdown(ctx)
		}

		if wokeDirty {
			if err := s.coalescePersistence(ctx); err != nil {
				return s.flushOnShutdown(ctx)
			}
		}

		if err := s.persistIfNeeded(ctx); err != nil {
			return err
		}
	}
}

func (s *MemoryStore) pollRevision(
	ctx context.Context,
	after uint64,
	filter Filter,
) (StateSnapshot, <-chan struct{}, time.Duration, bool, error) {
	unlock, err := s.lockCurrent(ctx)
	if err != nil {
		return StateSnapshot{}, nil, 0, false, err
	}
	defer unlock()

	if s.revision > after {
		return s.stateLocked(filter), nil, 0, true, nil
	}

	delay := defaultRevisionWatchInterval
	if s.hasAgingDetailLocked() {
		delay = defaultPersistenceSettle
	}

	return StateSnapshot{}, s.stateChanged, delay, false, nil
}

func waitRevisionSignal(
	ctx context.Context,
	changed <-chan struct{},
	timer **time.Timer,
	delay time.Duration,
) error {
	resetTimer(timer, delay)

	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for registry revision: %w", ctx.Err())
	case <-changed:
		drainTimer(*timer)
		return nil
	case <-(*timer).C:
		return nil
	}
}

func stopTimer(timer **time.Timer) {
	if *timer != nil {
		(*timer).Stop()
	}
}

func resetTimer(timer **time.Timer, delay time.Duration) {
	if *timer == nil {
		*timer = time.NewTimer(delay)
		return
	}

	(*timer).Reset(delay)
}

func drainTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func (s *MemoryStore) waitPersistenceEvent(
	ctx context.Context,
	timer **time.Timer,
) (bool, bool) {
	resetTimer(timer, s.nextPersistenceWait())

	select {
	case <-ctx.Done():
		return false, true
	case <-s.dirty:
		drainTimer(*timer)
		return true, false
	case <-(*timer).C:
		return false, false
	}
}

func (s *MemoryStore) persistIfNeeded(ctx context.Context) error {
	if !s.persistNeeded() {
		return nil
	}

	if err := s.persist(ctx, false); err != nil {
		if ctx.Err() != nil {
			return s.flushOnShutdown(ctx)
		}

		return fmt.Errorf("persisting registry snapshot: %w", err)
	}

	return nil
}

func (s *MemoryStore) nextPersistenceWait() time.Duration {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()

	if s.hasAnyTombstonesLocked() {
		return defaultPersistenceMaxDelay
	}

	if s.storageRevision > s.persistedRevision {
		if s.unjournaledRevision > s.persistedRevision {
			return defaultPersistenceSettle
		}

		interval := s.backgroundPersistInterval
		if s.visibleRevision > s.persistedRevision {
			interval = s.visiblePersistInterval
		}

		remaining := interval - time.Since(s.persistedAt)
		if remaining <= 0 {
			return defaultPersistenceSettle
		}

		return remaining
	}

	return defaultIdlePersistenceCheck
}

func (s *MemoryStore) hasAnyTombstonesLocked() bool {
	if len(s.snapshot.EndedProcesses) > 0 {
		return true
	}

	for _, session := range s.snapshot.Sessions {
		if session.Presence() == PresenceGone {
			return true
		}
	}

	return false
}

func (s *MemoryStore) persistNeeded() bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()

	if s.owner == nil {
		return false
	}

	if !s.filesUnchangedLocked() {
		return true
	}

	if hasExpiredTombstones(s.snapshot, s.now().UTC(), s.tombstoneTTL) {
		return true
	}

	return s.persistDueLocked(false)
}

func (s *MemoryStore) stateLocked(filter Filter) StateSnapshot {
	sessions := make([]Session, 0, len(s.snapshot.Sessions))
	for _, stored := range s.snapshot.Sessions {
		if !matchesFilterState(stored, filter) || !matchesFilterScope(stored, filter) {
			continue
		}

		session := cloneSessionValue(stored)
		session.SchemaVersion = StoreSchemaVersion
		sessions = append(sessions, session)
	}

	sortSessions(sessions)

	return StateSnapshot{
		Revision:  s.revision,
		UpdatedAt: s.snapshot.UpdatedAt,
		Sessions:  sessions,
	}
}

// persist checkpoints the snapshot and truncates the journal. Unless force is
// set or the journal lacks a visible change, it writes only once the visible
// interval, or for evidence-only refreshes the background interval, has elapsed.
func (s *MemoryStore) persist(ctx context.Context, force bool) error {
	select {
	case s.flush <- struct{}{}:
		defer func() { <-s.flush }()
	case <-ctx.Done():
		return fmt.Errorf("waiting to flush registry: %w", ctx.Err())
	}

	lock, err := s.lockFiles(ctx)
	if err != nil {
		return err
	}

	s.stateMu.Lock()

	data, err := s.checkpointDueLocked(ctx, force)
	if err != nil || data == nil {
		err = s.unlockFilesLocked(lock, err)
		s.stateMu.Unlock()

		return err
	}

	revision := s.storageRevision
	sequence := s.snapshot.JournalSequence
	// A checkpoint that fails midway leaves a journal of unknown content.
	s.journal = journalPosition{info: nil, offset: 0}
	s.stateMu.Unlock()

	err = newStoreFiles(s.path).persistJournalSnapshot(data)

	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if err == nil {
		err = s.checkpointWrittenLocked(sequence)
	}

	if err == nil {
		s.persistedRevision = revision
		s.persistedAt = time.Now()
	}

	return s.unlockFilesLocked(lock, err)
}

func (s *MemoryStore) checkpointDueLocked(ctx context.Context, force bool) ([]byte, error) {
	if s.owner == nil {
		return nil, nil
	}

	if err := s.consumeJournalLocked(ctx); err != nil {
		return nil, err
	}

	s.expireTombstonesLocked()

	if !s.persistDueLocked(force) {
		return nil, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("flushing registry: %w", err)
	}

	return encodeSnapshot(s.snapshot)
}

func (s *MemoryStore) persistDueLocked(force bool) bool {
	if s.storageRevision <= s.persistedRevision {
		return false
	}

	if force || s.unjournaledRevision > s.persistedRevision {
		return true
	}

	interval := s.backgroundPersistInterval
	if s.visibleRevision > s.persistedRevision {
		interval = s.visiblePersistInterval
	}

	return time.Since(s.persistedAt) >= interval
}

func (s *MemoryStore) expireTombstonesLocked() {
	now := s.now().UTC()
	if !hasExpiredTombstones(s.snapshot, now, s.tombstoneTTL) {
		return
	}

	candidate := cloneRegistrySnapshotForMutation(s.snapshot)
	expireTombstones(&candidate, now, s.tombstoneTTL)
	changes := stateChanges(
		State{Sessions: s.snapshot.Sessions, UpdatedAt: s.snapshot.UpdatedAt},
		State{Sessions: candidate.Sessions, UpdatedAt: candidate.UpdatedAt},
	)
	s.acceptUnjournaledLocked(candidate, changes)
}

func validateNativePayloadChanges(previous snapshot, candidate snapshot) error {
	for id, session := range candidate.Sessions {
		native := session.Observations.Native
		// The reducer replaces native observations on change. Unchanged pointers
		// belong to already validated state; only final retained payloads matter.
		if native == nil || native == previous.Sessions[id].Observations.Native ||
			len(native.RawPayload) == 0 ||
			json.Valid(native.RawPayload) {
			continue
		}
		// Ask the same codec used by persistence to construct its MarshalerError.
		// Valid payloads require no serialization or encoded copy on this path.
		_, err := json.Marshal(session)

		return fmt.Errorf("encoding store: %w", err)
	}

	return nil
}

func (s *MemoryStore) setNowForTest(now func() time.Time) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	s.now = now
}

func (s *MemoryStore) setFilesLockedForTest(hook func()) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	s.filesLocked = hook
}

func (s *MemoryStore) flushOnShutdown(ctx context.Context) error {
	if err := s.Flush(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("persisting final registry snapshot: %w", err)
	}

	return nil
}

func (s *MemoryStore) signalDirty() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

func (s *MemoryStore) coalescePersistence(ctx context.Context) error {
	settleTimer := time.NewTimer(defaultPersistenceSettle)
	defer settleTimer.Stop()

	maximumTimer := time.NewTimer(defaultPersistenceMaxDelay)
	defer maximumTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting to persist: %w", ctx.Err())
		case <-s.dirty:
			settleTimer.Reset(defaultPersistenceSettle)
		case <-settleTimer.C:
			return nil
		case <-maximumTimer.C:
			return nil
		}
	}
}
