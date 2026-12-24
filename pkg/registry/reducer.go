package registry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// applyObservationBatch reduces observations into snap and returns the saved
// sessions and the number of reports dropped because their process ended.
func (r Reducer) applyObservationBatch(
	ctx context.Context,
	snap *snapshot,
	observations []Observation,
	receivedAt time.Time,
) ([]Session, int, error) {
	saved := make([]Session, 0, len(observations))
	ended := 0

	for index := range observations {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("checking context: %w", err)
		}

		observation := observations[index]
		if observation.At.IsZero() {
			observation.At = receivedAt
		}

		if err := observation.Validate(r.rules); err != nil {
			return nil, 0, err
		}

		if endedProcessReport(*snap, observation) {
			ended++
			continue
		}

		candidate, session, keep, err := r.reduceOne(snap.Sessions, observation, receivedAt)
		if errors.Is(err, errObservationDropped) {
			snap.dropped = append(snap.dropped, err)

			saved = append(saved, snap.Sessions[session.ID])

			continue
		}

		if err != nil {
			return nil, 0, err
		}

		snap.Sessions = candidate

		if keep {
			saved = append(saved, session)
		}
	}

	snap.UpdatedAt = maxTime(snap.UpdatedAt, receivedAt)

	return saved, ended, nil
}

func (r Reducer) reduceOne(
	sessions map[string]Session,
	observation Observation,
	receivedAt time.Time,
) (map[string]Session, Session, bool, error) {
	var empty Session

	match := matchSession(sessions, observation)
	at := observationTime(observation.At, receivedAt)

	work, err := r.prepareReductionSessions(sessions, match, observation, at, receivedAt)
	if err != nil {
		return sessions, sessions[match.droppedID], false, err
	}

	id := match.id
	if id == "" && !r.observationCreatesSession(observation) {
		return work, empty, false, nil
	}

	session := targetReductionSession(work, id, observation, receivedAt)

	session, err = r.reduceSession(work, session, observation, at, receivedAt)
	if err != nil {
		return sessions, sessions[match.droppedID], false, err
	}

	work[session.ID] = session

	return work, session, true, nil
}

func (r Reducer) prepareReductionSessions(
	sessions map[string]Session,
	match sessionMatch,
	observation Observation,
	at time.Time,
	receivedAt time.Time,
) (map[string]Session, error) {
	work := sessions
	cloned := false

	if r.hasConflictingProcessSession(work, observation) {
		work = maps.Clone(sessions)
		cloned = true

		if err := r.retireConflictingProcessSessions(
			work,
			observation,
			at,
			receivedAt,
		); err != nil {
			return nil, err
		}
	}

	if match.id == match.processID && match.identityID != "" && match.processID != "" &&
		match.identityID != match.processID {
		if !cloned {
			work = maps.Clone(sessions)
		}

		reconcileIdentityProcessSessions(
			work,
			observation,
			at,
			match.identityID,
			match.processID,
		)
	}

	return work, nil
}

func targetReductionSession(
	work map[string]Session,
	id string,
	observation Observation,
	receivedAt time.Time,
) Session {
	if id == "" {
		id = sessionIDForObservation(observation)
	}

	session := work[id]
	if session.ID != "" && session.Harness != observation.Harness {
		return newSession(sessionIDForObservation(observation), observation.Harness, receivedAt)
	}

	if session.ID == "" {
		return newSession(id, observation.Harness, receivedAt)
	}

	return session
}

func (r Reducer) reduceSession(
	sessions map[string]Session,
	session Session,
	observation Observation,
	at time.Time, receivedAt time.Time,
) (Session, error) {
	// Sequence clocks must not become evidence for cross-process ordering.
	transition := transitionIncarnation(session, observation, at, false)

	baseline := session
	if transition.reset {
		baseline.Observations.Native = nil
	}

	// A stale lifecycle event still has to satisfy the reporter's sequence contract.
	at, err := sequencedObservationTime(baseline, observation, at)
	if err != nil {
		return Session{}, err
	}

	if duplicateSequencedReport(baseline, observation) {
		return session, nil
	}

	if !transition.accepted {
		return session, fmt.Errorf("%w: incarnation evidence", errObservationDropped)
	}

	if lateUnsequencedStart(session, observation, transition) {
		return session, fmt.Errorf("%w: late start report", errObservationDropped)
	}

	resumed := transition.reset && session.Incarnation.Process.Complete()
	if err := r.applyObservation(&session, observation, at, receivedAt, transition); err != nil {
		return session, err
	}

	if resumed {
		reconcileResumedProcessSession(sessions, &session, observation)
	}

	return session, nil
}

func newSession(id string, harness Harness, now time.Time) Session {
	var (
		location     Location
		observations Observations
		incarnation  Incarnation
	)

	activity := ActivityUnknown

	return Session{
		Incarnation:   incarnation,
		IdentityState: IdentityProvisional,
		SchemaVersion: StoreSchemaVersion,
		ID:            id,
		Harness:       harness,
		SessionID:     "",
		SessionPath:   "",
		ResumeCommand: nil,
		CWD:           "",
		ProjectRoot:   "",
		Process:       nil,
		Location:      location,

		Observations:      observations,
		CreatedAt:         now,
		UpdatedAt:         now,
		PresenceChangedAt: time.Time{},
		ActivityChangedAt: time.Time{},
		Liveness: NewLiveness(
			PresenceUnknown,
			ActivityValue(&activity),
			nil,
			time.Time{},
			"",
		),
		Detail: nil,
	}
}

func (r Reducer) applyObservation(
	session *Session,
	observation Observation,
	at time.Time, receivedAt time.Time,
	transition incarnationTransition,
) error {
	if previous := sourceSlotTime(
		*session,
		observation,
	); !transition.reset && !transition.terminal &&
		!previous.IsZero() {
		if at.Before(previous) {
			return fmt.Errorf(
				"%w: %s observation at %s precedes %s",
				errObservationDropped,
				observation.Kind(),
				at,
				previous,
			)
		}

		if at.Equal(previous) {
			if observationEquivalent(*session, observation, at) {
				return nil
			}

			return fmt.Errorf(
				"%w: %s observation at %s",
				ErrObservationConflict,
				observation.Kind(),
				at,
			)
		}
	}

	machine := lifecycleMachine{session: session}
	defer machine.trackChanges(at, transition.reset)()

	machine.commit(transition, at)
	storeObservation(session, observation, at)
	applyIdentity(session, observation)
	applyMetadata(session, observation)

	machine.apply(observation, r.rules.Policy(session.Harness), at)
	session.resolveDetail(r.rules.Policy(session.Harness), receivedAt)
	session.SchemaVersion = StoreSchemaVersion

	session.UpdatedAt = maxTime(session.UpdatedAt, receivedAt)

	return nil
}

// Asynchronous hook emitters can deliver a start or resume hook after a
// turn-start hook from the same process wins the store lock.
func lateUnsequencedStart(
	session Session,
	observation Observation,
	transition incarnationTransition,
) bool {
	if transition.reset || transition.terminal || observation.Kind() != EvidenceReport {
		return false
	}

	report := observation.Report()
	previous := session.Observations.Native

	return report != nil &&
		previous != nil &&
		report.starts() &&
		report.Reporter.Sequence == nil &&
		previous.Reporter.Sequence == nil &&
		previous.Lifecycle == nil &&
		activityEqual(report.Activity, new(ActivityIdle)) &&
		activityEqual(previous.Activity, new(ActivityRunning)) &&
		sameReportProcess(previous, report) &&
		strings.TrimSpace(previous.Reporter.Integration) == strings.TrimSpace(
			report.Reporter.Integration,
		)
}

func applyIdentity(session *Session, observation Observation) {
	if observationHasIdentity(observation) {
		session.IdentityState = IdentityIdentified
	}

	if observation.Subject.SessionID != "" {
		session.SessionID = observation.Subject.SessionID
	}

	if observation.Subject.SessionPath != "" {
		session.SessionPath = filepath.Clean(observation.Subject.SessionPath)
	}
}

func applyMetadata(session *Session, observation Observation) {
	if observation.ProcessIdentity() != nil && observation.ProcessIdentity().Complete() {
		process := *observation.ProcessIdentity()
		session.Process = &process

		if process.CWD != "" {
			session.CWD = process.CWD
		}

		if observation.Kind() == EvidenceSighting {
			return
		}
	}

	if (observation.Kind() == EvidenceReport || observation.Kind() == EvidenceListing) &&
		observation.Listing() != nil {
		applyListing(session, observation.Listing())
	}

	if observation.Location() != nil {
		session.Location = *observation.Location()

		if session.CWD == "" {
			session.CWD = observation.Location().PaneCurrentPath
		}
	}
}

func applyListing(session *Session, catalog *Listing) {
	if session.CWD == "" {
		session.CWD = catalog.CWD
	}

	if session.ProjectRoot == "" {
		session.ProjectRoot = catalog.ProjectRoot
	}

	if len(catalog.ResumeCommand) > 0 {
		session.ResumeCommand = append([]string(nil), catalog.ResumeCommand...)
	}
}

func deleteExpiredGoneSessions(
	sessions map[string]Session,
	now time.Time,
	deleteAfter time.Duration,
	changedAt func(Session) time.Time,
) int {
	if deleteAfter < 0 {
		return 0
	}

	deleted := 0

	for id, session := range sessions {
		at := changedAt(session)
		if session.Presence() != PresenceGone || at.IsZero() || now.Sub(at) < deleteAfter {
			continue
		}

		delete(sessions, id)

		deleted++
	}

	return deleted
}

// removeGoneProcessOnlySessions drops gone sessions that have only process
// identity and records their processes as ended. No native report can match
// them and a process start identity never recurs, so their tombstones protect
// nothing. Removal runs after a whole batch, so matching within the batch
// still sees them.
func removeGoneProcessOnlySessions(snap *snapshot) int {
	removed := 0

	for id, session := range snap.Sessions {
		if session.Presence() != PresenceGone || !processOnlySession(session) {
			continue
		}

		if session.Process != nil && session.Process.Complete() {
			if snap.EndedProcesses == nil {
				snap.EndedProcesses = make(map[string]time.Time)
			}

			snap.EndedProcesses[endedProcessKey(*session.Process)] = goneSince(session)
		}

		delete(snap.Sessions, id)

		removed++
	}

	return removed
}

func endedProcessKey(process ProcessIdentity) string {
	return strconv.Itoa(process.PID) + ":" + process.StartIdentity
}

// endedProcessReport reports whether observation is a native report from an
// ended process that no remaining session matches. Such a report arrived after
// its process-only session was removed and would otherwise recreate it.
func endedProcessReport(snap snapshot, observation Observation) bool {
	process := observation.ProcessIdentity()
	if observation.Kind() != EvidenceReport || process == nil || !process.Complete() {
		return false
	}

	if _, ended := snap.EndedProcesses[endedProcessKey(*process)]; !ended {
		return false
	}

	return findMatchingSession(snap.Sessions, observation) == ""
}

// pruneEndedProcesses forgets ended processes recorded at least ttl before now.
func pruneEndedProcesses(snap *snapshot, now time.Time, ttl time.Duration) {
	for key, at := range snap.EndedProcesses {
		if now.Sub(at) >= ttl {
			delete(snap.EndedProcesses, key)
		}
	}

	if len(snap.EndedProcesses) == 0 {
		snap.EndedProcesses = nil
	}
}

func hasExpiredTombstones(snap snapshot, now time.Time, ttl time.Duration) bool {
	for _, session := range snap.Sessions {
		if session.Presence() == PresenceGone &&
			(processOnlySession(session) || now.Sub(goneSince(session)) >= ttl) {
			return true
		}
	}

	for _, at := range snap.EndedProcesses {
		if now.Sub(at) >= ttl {
			return true
		}
	}

	return false
}

func goneSince(session Session) time.Time {
	if session.PresenceChangedAt.IsZero() {
		return session.UpdatedAt
	}

	return session.PresenceChangedAt
}

// expireTombstones removes gone process-only sessions and identified gone
// sessions that have been gone for at least ttl, and forgets ended processes
// after the same ttl. The ttl window keeps late native reports from an ended
// incarnation from reviving the session. It returns the sessions removed.
func expireTombstones(snap *snapshot, now time.Time, ttl time.Duration) int {
	removed := removeGoneProcessOnlySessions(snap)
	for id, session := range snap.Sessions {
		if session.Presence() != PresenceGone {
			continue
		}

		if now.Sub(goneSince(session)) < ttl {
			continue
		}

		delete(snap.Sessions, id)

		removed++
	}

	pruneEndedProcesses(snap, now, ttl)

	return removed
}

func processOnlySession(session Session) bool {
	return session.IdentityState == IdentityProvisional && session.Observations.Native == nil &&
		session.SessionID == "" &&
		session.SessionPath == ""
}

func (r Reducer) observationCreatesSession(observation Observation) bool {
	switch observation.Kind() {
	case EvidenceVerification:
		return false
	case EvidenceListing:
		return r.rules.Policy(observation.Harness).CatalogCreates && observation.Listing().Current
	case EvidenceReport, EvidenceSighting, EvidencePlacement, EvidenceReading:
		return true
	default:
		return true
	}
}
