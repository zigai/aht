package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"
)

const maxJournalBytes = 64 << 20

var (
	ErrJournalTooLarge = errors.New("registry journal exceeds size limit")
	ErrStoreOwned      = errors.New("registry already has a live owner")
	ErrStoreClosed     = errors.New("registry owner is closed")
)

var errJournalSequenceExhausted = errors.New("registry journal sequence exhausted")

type Journal struct{ *FileStore }

type journalEntry struct {
	Sequence     uint64         `json:"sequence"`
	ReceivedAt   time.Time      `json:"received_at"`
	Observations []Observation  `json:"observations,omitempty"`
	DeleteAfter  *time.Duration `json:"delete_after,omitempty"`
	Reset        bool           `json:"reset,omitempty"`
}

type journalWrite struct {
	file registryFile
	dir  string
}

type journalResult struct {
	changes  []Change
	sessions []Session
	gc       GCResult
	reset    ResetResult
	// ended counts reports dropped because their process already ended.
	ended int
}

func NewJournal(path string, rules Rules) *Journal {
	return &Journal{FileStore: NewFileStore(path, rules)}
}

func (s *Journal) Observe(ctx context.Context, observation Observation) (Session, error) {
	result, err := s.transact(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   s.now().UTC(),
			Observations: []Observation{observation},
			DeleteAfter:  nil,
			Reset:        false,
		},
	)
	if err != nil {
		return Session{}, err
	}

	if len(result.sessions) > 0 {
		return result.sessions[0], nil
	}

	if result.ended > 0 {
		return Session{}, ErrProcessEnded
	}

	snap, err := s.load(ctx)
	if err != nil {
		return Session{}, err
	}

	id := findMatchingSession(snap.Sessions, observation)
	if id == "" {
		id = sessionIDForObservation(observation)
	}

	return s.Get(ctx, id)
}

func (s *Journal) ObserveBatch(ctx context.Context, observations []Observation) ([]Session, error) {
	result, err := s.transact(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   s.now().UTC(),
			Observations: observations,
			DeleteAfter:  nil,
			Reset:        false,
		},
	)

	return result.sessions, err
}

func (s *Journal) GC(ctx context.Context, deleteAfter time.Duration) (GCResult, error) {
	result, err := s.transact(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   s.now().UTC(),
			Observations: nil,
			DeleteAfter:  &deleteAfter,
			Reset:        false,
		},
	)

	return result.gc, err
}

func (s *Journal) Reset(ctx context.Context) (ResetResult, error) {
	result, err := s.transact(
		ctx,
		journalEntry{
			Sequence:     0,
			ReceivedAt:   s.now().UTC(),
			Observations: nil,
			DeleteAfter:  nil,
			Reset:        true,
		},
	)

	return result.reset, err
}

func (s *Journal) transact(ctx context.Context, entry journalEntry) (journalResult, error) {
	if err := registryFSFor(s.path).MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return journalResult{}, fmt.Errorf("creating state directory: %w", err)
	}

	lock, err := openStoreLock(ctx, storeLockPath(s.path), s.onLockContention)
	if err != nil {
		return journalResult{}, err
	}

	result, err := s.transactLocked(ctx, entry)

	return result, closeStoreLock(lock, err)
}

func (s *Journal) transactLocked(ctx context.Context, entry journalEntry) (journalResult, error) {
	files := newStoreFiles(s.path)
	if entry.Reset {
		cleared := s.resetCleared(ctx)
		_, result, err := files.resetJournalSnapshot(ctx, entry.ReceivedAt, 0, cleared)

		return result, err
	}

	snap, err := s.loadSnapshot()
	if err != nil {
		return journalResult{}, err
	}

	entries, err := files.readJournal()
	if err != nil {
		return journalResult{}, err
	}

	if err := s.reducer.foldJournal(ctx, &snap, entries); err != nil {
		return journalResult{}, err
	}

	entry.Sequence = snap.JournalSequence + 1

	result, err := s.reducer.applyJournalEntry(ctx, &snap, entry)
	if err != nil {
		return journalResult{}, err
	}

	if err := validateSnapshot(snap); err != nil {
		return journalResult{}, err
	}

	if err := ctx.Err(); err != nil {
		return journalResult{}, fmt.Errorf("updating registry: %w", err)
	}

	owner, err := openOwnerLock(ownerLockPath(s.path))
	if err != nil && !errors.Is(err, ErrStoreOwned) {
		return journalResult{}, err
	}

	if owner != nil {
		return result, closeStoreLock(owner, files.persistSnapshot(snap))
	}

	if err := files.appendJournal(entry); err != nil {
		return journalResult{}, err
	}

	return result, nil
}

func (s *Journal) resetCleared(ctx context.Context) int {
	snap, err := s.loadSnapshot()
	if err != nil {
		// Reset must still clear a store that does not load; -1 counts the
		// sessions the snapshot header lists.
		return -1
	}

	entries, err := newStoreFiles(s.path).readJournal()
	if err != nil {
		return -1
	}

	if err := s.reducer.foldJournal(ctx, &snap, entries); err != nil {
		return -1
	}

	return len(snap.Sessions)
}

func (r Reducer) applyJournalEntry(
	ctx context.Context,
	snap *snapshot,
	entry journalEntry,
) (journalResult, error) {
	before := State{Sessions: maps.Clone(snap.Sessions), UpdatedAt: snap.UpdatedAt}
	return r.applyJournalEntryAgainst(ctx, snap, before, entry)
}

func (r Reducer) applyJournalEntryAgainst(
	ctx context.Context,
	snap *snapshot,
	before State,
	entry journalEntry,
) (journalResult, error) {
	var result journalResult

	switch {
	case entry.Reset:
		result.reset = ResetResult{Cleared: len(snap.Sessions), Remaining: 0}
		*snap = newSnapshot()
		snap.UpdatedAt = entry.ReceivedAt
	case entry.DeleteAfter != nil:
		result.gc.Deleted = deleteExpiredGoneSessions(
			snap.Sessions,
			entry.ReceivedAt,
			*entry.DeleteAfter,
			func(session Session) time.Time { return session.PresenceChangedAt },
		)
		if *entry.DeleteAfter >= 0 {
			pruneEndedProcesses(snap, entry.ReceivedAt, *entry.DeleteAfter)
		}

		result.gc.Remaining = len(snap.Sessions)
		snap.UpdatedAt = maxTime(snap.UpdatedAt, entry.ReceivedAt)
	default:
		saved, ended, err := r.applyObservationBatch(
			ctx,
			snap,
			entry.Observations,
			entry.ReceivedAt,
		)
		if err != nil {
			return journalResult{}, err
		}

		removeGoneProcessOnlySessions(snap)

		result.sessions = saved
		result.ended = ended
	}

	snap.JournalSequence = entry.Sequence
	result.changes = stateChanges(before, State{Sessions: snap.Sessions, UpdatedAt: snap.UpdatedAt})

	return result, nil
}

func (r Reducer) foldJournal(
	ctx context.Context,
	snap *snapshot,
	entries []decodedJournalEntry,
) error {
	if err := validateJournalSequences(snap.JournalSequence, entries); err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.Sequence <= snap.JournalSequence {
			continue
		}

		for index := range entry.Observations {
			if err := entry.rejected[index]; err != nil {
				return err
			}
		}

		if _, err := r.applyJournalEntry(ctx, snap, entry.journalEntry); err != nil {
			return err
		}
	}

	return nil
}

type storeFiles struct {
	path        string
	dir         string
	journalPath string
}

func newStoreFiles(path string) storeFiles {
	return storeFiles{
		path:        path,
		dir:         filepath.Dir(path),
		journalPath: journalPath(path),
	}
}

func (f storeFiles) readJournal() ([]decodedJournalEntry, error) {
	data, err := readSnapshotFile(f.journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("reading journal: %w", err)
	}

	entries, _, err := decodeJournal(data)

	return entries, err
}

// decodeJournal decodes the complete lines of data and returns their length.
func decodeJournal(data []byte) ([]decodedJournalEntry, int, error) {
	var entries []decodedJournalEntry

	data = data[:bytes.LastIndexByte(data, '\n')+1]
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}

		entry, err := decodeJournalEntry(line)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: decoding journal: %w", ErrCorruptStore, err)
		}

		entries = append(entries, entry)
	}

	return entries, len(data), nil
}

func (f storeFiles) appendJournal(entry journalEntry) error {
	written, err := f.writeJournalEntry(entry)
	if err != nil {
		return err
	}

	return written.sync()
}

func (f storeFiles) writeJournalEntry(entry journalEntry) (journalWrite, error) {
	data, err := json.Marshal(entry)
	if err != nil {
		return journalWrite{}, fmt.Errorf("encoding journal: %w", err)
	}

	data = append(data, '\n')

	created, err := f.journalMissing()
	if err != nil {
		return journalWrite{}, err
	}

	file, err := registryFSFor(
		f.path,
	).OpenFile(f.journalPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return journalWrite{}, fmt.Errorf("opening journal: %w", err)
	}

	if err := writeJournal(file, data); err != nil {
		return journalWrite{}, errors.Join(err, file.Close())
	}

	written := journalWrite{file: file, dir: ""}
	// The directory entry needs syncing only when the journal file is new.
	if created {
		written.dir = f.dir
	}

	return written, nil
}

func (w journalWrite) close() error {
	if err := w.file.Close(); err != nil {
		return fmt.Errorf("closing journal: %w", err)
	}

	return nil
}

func (w journalWrite) sync() error {
	if w.file == nil {
		return nil
	}

	syncErr := w.file.Sync()
	if syncErr != nil {
		syncErr = fmt.Errorf("syncing journal: %w", syncErr)
	}

	if err := errors.Join(syncErr, w.file.Close()); err != nil || w.dir == "" {
		return err
	}

	return syncDir(w.dir)
}

func (f storeFiles) journalMissing() (bool, error) {
	_, err := registryFSFor(f.path).Lstat(f.journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("stating journal: %w", err)
	}

	return false, nil
}

func writeJournal(file registryFile, data []byte) error {
	offset, err := journalAppendOffset(file)
	if err != nil {
		return err
	}

	if offset+int64(len(data)) > maxJournalBytes {
		return ErrJournalTooLarge
	}

	if _, err := file.Write(data); err != nil {
		return errors.Join(
			fmt.Errorf("appending journal: %w", err),
			file.Truncate(offset),
			file.Sync(),
		)
	}

	return nil
}

func (f storeFiles) persistSnapshot(snap snapshot) error {
	data, err := encodeSnapshot(snap)
	if err != nil {
		return err
	}

	return f.persistJournalSnapshot(data)
}

func (f storeFiles) persistJournalSnapshot(data []byte) error {
	if err := writeRegistryAtomic(f.path, data); err != nil {
		return err
	}

	info, err := registryFSFor(f.path).Lstat(f.journalPath)
	if err == nil && info.Size() == 0 {
		return nil
	}

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stating journal: %w", err)
	}

	created := err != nil

	file, err := registryFSFor(
		f.path,
	).OpenFile(f.journalPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("truncating journal: %w", err)
	}

	if err := errors.Join(file.Sync(), file.Close()); err != nil || !created {
		return err
	}

	return syncDir(f.dir)
}

func journalAppendOffset(file registryFile) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("stating journal: %w", err)
	}

	if info.Size() == 0 {
		return 0, nil
	}

	var last [1]byte
	if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
		return 0, fmt.Errorf("reading journal tail: %w", err)
	}

	if last[0] == '\n' {
		return info.Size(), nil
	}

	data, err := readSnapshotFile(file.Name())
	if err != nil {
		return 0, err
	}

	offset := int64(bytes.LastIndexByte(data, '\n') + 1)
	if err := file.Truncate(offset); err != nil {
		return 0, fmt.Errorf("discarding incomplete journal tail: %w", err)
	}

	return offset, nil
}

func (r Reducer) replayJournal(
	ctx context.Context,
	previous snapshot,
	entries []decodedJournalEntry,
) (snapshot, []error, error) {
	if err := validateJournalSequences(previous.JournalSequence, entries); err != nil {
		return snapshot{}, nil, err
	}

	candidate := cloneRegistrySnapshotForMutation(previous)

	var rejected []error

	var err error

	for _, replay := range entries {
		entry := replay.journalEntry
		if entry.Sequence <= candidate.JournalSequence {
			continue
		}

		if entry.Reset || entry.DeleteAfter != nil {
			if _, err := r.applyJournalEntry(ctx, &candidate, entry); err != nil {
				return snapshot{}, nil, err
			}

			continue
		}

		var dropped []error

		candidate, dropped, err = r.replayObservations(ctx, candidate, replay)
		if err != nil {
			return snapshot{}, nil, err
		}

		rejected = append(rejected, dropped...)

		candidate.JournalSequence = entry.Sequence
		candidate.UpdatedAt = maxTime(candidate.UpdatedAt, entry.ReceivedAt)
	}

	return candidate, rejected, nil
}

func (f storeFiles) resetJournalSnapshot(
	ctx context.Context,
	at time.Time,
	sequence uint64,
	cleared int,
) (snapshot, journalResult, error) {
	sequence, cleared, err := f.resetJournalPosition(sequence, cleared)
	if err != nil {
		return snapshot{}, journalResult{}, err
	}

	if sequence == ^uint64(0) {
		return snapshot{}, journalResult{}, errJournalSequenceExhausted
	}

	snap := newSnapshot()
	snap.JournalSequence = sequence + 1
	snap.UpdatedAt = at
	entry := journalEntry{
		Sequence:     snap.JournalSequence,
		ReceivedAt:   at,
		Reset:        true,
		Observations: nil,
		DeleteAfter:  nil,
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return snapshot{}, journalResult{}, fmt.Errorf("encoding reset: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return snapshot{}, journalResult{}, fmt.Errorf("resetting registry: %w", err)
	}

	// Publish the reset before the checkpoint so crashes and a live owner
	// cannot replay discarded entries or restore pre-reset memory.
	if err := writeRegistryAtomic(f.journalPath, append(data, '\n')); err != nil {
		return snapshot{}, journalResult{}, err
	}

	if err := f.persistSnapshot(snap); err != nil {
		return snapshot{}, journalResult{}, err
	}

	return snap, journalResult{
		reset:    ResetResult{Cleared: cleared, Remaining: 0},
		changes:  nil,
		sessions: nil,
		gc:       GCResult{Deleted: 0, Remaining: 0},
		ended:    0,
	}, nil
}

func (r Reducer) replayObservations(
	ctx context.Context,
	candidate snapshot,
	replay decodedJournalEntry,
) (snapshot, []error, error) {
	var rejected []error

	for index, observation := range replay.Observations {
		if err := replay.rejected[index]; err != nil {
			rejected = append(rejected, fmt.Errorf(
				"journal sequence %d observation %d: %w", replay.Sequence, index, err,
			))

			continue
		}

		next, dropped, err := r.replayObservation(ctx, candidate, replay.journalEntry, observation)
		if err != nil {
			return snapshot{}, nil, err
		}

		for _, err := range dropped {
			rejected = append(
				rejected,
				fmt.Errorf("journal sequence %d observation %d: %w", replay.Sequence, index, err),
			)
		}

		candidate = next
	}

	removeGoneProcessOnlySessions(&candidate)

	return candidate, rejected, nil
}

func (r Reducer) replayObservation(
	ctx context.Context,
	candidate snapshot,
	entry journalEntry,
	observation Observation,
) (snapshot, []error, error) {
	next := cloneRegistrySnapshotForMutation(candidate)

	if _, _, err := r.applyObservationBatch(
		ctx,
		&next,
		[]Observation{observation},
		entry.ReceivedAt,
	); err != nil {
		if errors.Is(err, ErrObservationConflict) || errors.Is(err, ErrInvalidObservation) ||
			errors.Is(err, ErrUnknownHarness) {
			return candidate, []error{err}, nil
		}

		return snapshot{}, nil, err
	}

	next.JournalSequence = entry.Sequence
	dropped := next.dropped
	next.dropped = nil

	return next, dropped, nil
}

func (f storeFiles) resetJournalPosition(sequence uint64, cleared int) (uint64, int, error) {
	var header struct {
		Sequence uint64                     `json:"journal_sequence"`
		Sessions map[string]json.RawMessage `json:"sessions"`
	}

	data, err := readSnapshotFile(f.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrStoreTooLarge) {
		return 0, 0, err
	}

	if json.Unmarshal(data, &header) == nil {
		sequence = max(sequence, header.Sequence)
		if cleared < 0 {
			cleared = len(header.Sessions)
		}
	}

	cleared = max(cleared, 0)

	data, err = readSnapshotFile(f.journalPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrStoreTooLarge) {
		return 0, 0, err
	}

	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		var header struct {
			Sequence uint64 `json:"sequence"`
		}
		if json.Unmarshal(line, &header) == nil {
			sequence = max(sequence, header.Sequence)
		}
	}

	return sequence, cleared, nil
}

func validateJournalSequences(snapshotSeq uint64, entries []decodedJournalEntry) error {
	for index, entry := range entries {
		if entry.Sequence == 0 {
			return fmt.Errorf("%w: journal entry %d has zero sequence", ErrCorruptStore, index)
		}

		if index > 0 && entry.Sequence != entries[index-1].Sequence+1 {
			return fmt.Errorf(
				"%w: journal sequence %d after %d",
				ErrCorruptStore,
				entry.Sequence,
				entries[index-1].Sequence,
			)
		}
	}

	for _, entry := range entries {
		if entry.Sequence <= snapshotSeq {
			continue
		}

		if entry.Sequence != snapshotSeq+1 && !entry.Reset {
			return fmt.Errorf(
				"%w: journal sequence %d skips expected %d",
				ErrCorruptStore,
				entry.Sequence,
				snapshotSeq+1,
			)
		}

		break
	}

	return nil
}
