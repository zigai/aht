package registry

import (
	"cmp"
	"slices"
)

type Change struct {
	ID      string
	Removed bool
}

func stateChanges(before State, after State) []Change {
	var changes []Change

	for id, previous := range before.Sessions {
		current, exists := after.Sessions[id]
		if !exists {
			changes = append(changes, Change{ID: id, Removed: true})
			continue
		}

		if !consumerStateEqual(previous, current) {
			changes = append(changes, Change{ID: id, Removed: false})
		}
	}

	for id := range after.Sessions {
		if _, exists := before.Sessions[id]; !exists {
			changes = append(changes, Change{ID: id, Removed: false})
		}
	}

	slices.SortFunc(changes, func(a, b Change) int { return cmp.Compare(a.ID, b.ID) })

	return changes
}

func consumerStateEqual(left Session, right Session) bool {
	return consumerIdentityEqual(left, right) &&
		consumerTimestampsEqual(left, right) &&
		consumerExtrasEqual(left, right) &&
		livenessConsumerEqual(left.Liveness, right.Liveness)
}

func consumerIdentityEqual(left Session, right Session) bool {
	return left.IdentityState == right.IdentityState &&
		left.SchemaVersion == right.SchemaVersion &&
		left.ID == right.ID &&
		left.Harness == right.Harness &&
		left.SessionID == right.SessionID &&
		left.SessionPath == right.SessionPath &&
		left.CWD == right.CWD &&
		left.ProjectRoot == right.ProjectRoot &&
		left.Location == right.Location
}

func consumerTimestampsEqual(left Session, right Session) bool {
	return left.CreatedAt.Equal(right.CreatedAt) &&
		left.PresenceChangedAt.Equal(right.PresenceChangedAt) &&
		left.ActivityChangedAt.Equal(right.ActivityChangedAt)
}

func consumerExtrasEqual(left Session, right Session) bool {
	return (left.ResumeCommand == nil) == (right.ResumeCommand == nil) &&
		slices.Equal(left.ResumeCommand, right.ResumeCommand) &&
		processPtrEqual(left.Process, right.Process) &&
		stateDetailEqual(left.Detail, right.Detail)
}

func processPtrEqual(left *ProcessIdentity, right *ProcessIdentity) bool {
	if left == nil || right == nil {
		return left == right
	}

	return *left == *right
}

func stateDetailEqual(left *StateDetail, right *StateDetail) bool {
	if left == nil || right == nil {
		return left == right
	}

	return left.Value == right.Value &&
		left.Quality == right.Quality &&
		left.Authority == right.Authority &&
		left.ObservedAt.Equal(right.ObservedAt)
}

func livenessConsumerEqual(left Liveness, right Liveness) bool {
	switch l := left.(type) {
	case nil:
		return right == nil
	case Live:
		r, ok := right.(Live)
		return ok && activeLivenessEqual(l.Activity, l.Decision, r.Activity, r.Decision)
	case Unknown:
		r, ok := right.(Unknown)
		return ok && activeLivenessEqual(l.Activity, l.Decision, r.Activity, r.Decision)
	case Gone:
		r, ok := right.(Gone)
		return ok && goneLivenessEqual(l, r)
	default:
		return false
	}
}

func activeLivenessEqual(
	leftActivity Activity,
	leftDecision *ActivityDecision,
	rightActivity Activity,
	rightDecision *ActivityDecision,
) bool {
	return leftActivity == rightActivity && decisionConsumerEqual(leftDecision, rightDecision)
}

func goneLivenessEqual(left Gone, right Gone) bool {
	return left.At.Equal(right.At) && left.Reason == right.Reason &&
		decisionConsumerEqual(left.Decision, right.Decision)
}

func decisionConsumerEqual(left *ActivityDecision, right *ActivityDecision) bool {
	if left == nil || right == nil {
		return left == right
	}

	return left.Authority == right.Authority &&
		left.Reason == right.Reason &&
		left.RuleID == right.RuleID &&
		left.ManifestSource == right.ManifestSource &&
		left.ManifestVersion == right.ManifestVersion &&
		left.FallbackReason == right.FallbackReason &&
		left.Process == right.Process
}
