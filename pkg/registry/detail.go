package registry

import (
	"time"
)

const (
	ActivityDetailPermission ActivityDetail = "permission"
	ActivityDetailQuestion   ActivityDetail = "question"
	ActivityDetailGeneral    ActivityDetail = "general"
	ActivityDetailUsageLimit ActivityDetail = "usage_limit"
)

const (
	DetailQualityCurrent     DetailQuality = "current"
	DetailQualityStale       DetailQuality = "stale"
	DetailQualityMissing     DetailQuality = "missing"
	DetailQualityUnsupported DetailQuality = "unsupported"
)

type (
	ActivityDetail string
	DetailQuality  string
)

type DetailSupport struct {
	Permission bool `json:"permission"`
	Question   bool `json:"question"`
	UsageLimit bool `json:"usage_limit"`
}

type DetailCapabilities struct {
	Native DetailSupport `json:"native"`
	Screen DetailSupport `json:"screen"`
}

type DetailEvidence struct {
	Value      ActivityDetail `json:"value"`
	ObservedAt time.Time      `json:"observed_at"`
}

type StateDetail struct {
	Value      ActivityDetail `json:"value,omitempty"`
	Quality    DetailQuality  `json:"quality"`
	Authority  Authority      `json:"authority,omitempty"`
	ObservedAt time.Time      `json:"observed_at,omitzero"`
}

func (d ActivityDetail) ValidFor(activity Activity) bool {
	switch activity {
	case ActivityWaiting:
		return d == ActivityDetailPermission || d == ActivityDetailQuestion
	case ActivityFailed:
		return d == ActivityDetailGeneral || d == ActivityDetailUsageLimit
	case ActivityRunning, ActivityIdle, ActivityInterrupted, ActivityUnknown:
		return false
	}

	return false
}

func (support DetailSupport) Supports(activity Activity) bool {
	return activity == ActivityFailed ||
		activity == ActivityWaiting && (support.Permission || support.Question)
}

func hasDetailActivityValue(activity Activity, ok bool) bool {
	return ok && (activity == ActivityWaiting || activity == ActivityFailed)
}

func (s *Session) resolveDetail(policy Policy, now time.Time) {
	s.Detail = nil

	activity, ok := s.activityValue()
	if s.Presence() != PresenceLive || !hasDetailActivityValue(activity, ok) {
		return
	}

	decision := s.Decision()
	if decision == nil || s.Process == nil || !decision.Process.Equal(*s.Process) {
		s.Detail = &StateDetail{
			Value:      "",
			Quality:    DetailQualityMissing,
			Authority:  "",
			ObservedAt: time.Time{},
		}

		return
	}

	evidence, support, detailAuthority := s.selectedDetail(policy, activity, decision.Authority)

	detail := StateDetail{
		Value:      "",
		Quality:    DetailQualityMissing,
		Authority:  detailAuthority,
		ObservedAt: time.Time{},
	}
	if !support.Supports(activity) {
		detail.Quality = DetailQualityUnsupported
	}

	if activity == ActivityFailed {
		detail.Value = ActivityDetailGeneral
	}

	if evidence != nil && evidence.Value.ValidFor(activity) {
		detail.Value, detail.ObservedAt, detail.Quality = evidence.Value, evidence.ObservedAt, DetailQualityCurrent
		// A terminal record is the program's standing state, so it does not age.
		if detailAuthority != AuthorityTerminal &&
			invalidHookTimeReason(evidence.ObservedAt, now) != "" {
			detail.Quality = DetailQualityStale
		}
	}

	s.Detail = &detail
}

func (s Session) selectedDetail(
	policy Policy,
	activity Activity,
	authority Authority,
) (*DetailEvidence, DetailSupport, Authority) {
	switch authority {
	case AuthorityHook:
		return s.matchingNativeDetail(policy), policy.Details.Native, AuthorityHook
	case AuthorityScreen:
		return s.matchingScreenDetail(activity), policy.Details.Screen, AuthorityScreen
	case AuthorityTerminal:
		return s.terminalDetail(policy, activity)
	case AuthorityProcess:
		return nil, DetailSupport{}, AuthorityProcess
	}

	return nil, DetailSupport{}, authority
}

func (s Session) terminalDetail(
	policy Policy,
	activity Activity,
) (*DetailEvidence, DetailSupport, Authority) {
	support := DetailSupport{Permission: true, Question: true, UsageLimit: false}
	screen := s.matchingScreenDetail(activity)

	if activity == ActivityFailed && (screen == nil || screen.Value == ActivityDetailGeneral) {
		if native := s.finerNativeFailureDetail(policy); native != nil {
			return native, policy.Details.Native, AuthorityHook
		}
	}

	return screen, support, AuthorityTerminal
}

func (s Session) matchingScreenDetail(activity Activity) *DetailEvidence {
	screen := s.Observations.Screen
	if screen == nil || !screen.Process.Equal(*s.Process) || screen.Activity != activity ||
		screen.Detail == "" {
		return nil
	}

	return &DetailEvidence{Value: screen.Detail, ObservedAt: screen.ObservedAt}
}

func (s Session) finerNativeFailureDetail(policy Policy) *DetailEvidence {
	if policy.Reporter == "" {
		return nil
	}

	native := s.Observations.Native
	if native == nil || native.Activity == nil || *native.Activity != ActivityFailed {
		return nil
	}

	evidence := s.matchingNativeDetail(policy)
	if evidence == nil || evidence.Value == "" || evidence.Value == ActivityDetailGeneral ||
		!evidence.Value.ValidFor(ActivityFailed) {
		return nil
	}

	return evidence
}

func (s Session) matchingNativeDetail(policy Policy) *DetailEvidence {
	native := s.Observations.Native
	if native == nil || !native.Process.Equal(*s.Process) || nativeEnded(native) {
		return nil
	}

	if native.Reporter.Integration != policy.Reporter {
		return nil
	}

	return native.Detail
}

func (s Session) nativeDetail(
	report *Report,
	process ProcessIdentity,
	at time.Time,
) *DetailEvidence {
	if report.Ends() || report.starts() {
		return nil
	}

	if report.Detail != nil {
		if *report.Detail == "" {
			return nil
		}

		if report.DetailObservedAt != nil {
			at = *report.DetailObservedAt
		}

		return &DetailEvidence{Value: *report.Detail, ObservedAt: at}
	}

	if report.Activity != nil && *report.Activity == ActivityFailed {
		return &DetailEvidence{Value: ActivityDetailGeneral, ObservedAt: at}
	}

	if report.Activity != nil || !s.retainNativeDetail(report, process) {
		return nil
	}

	return clonePtr(s.Observations.Native.Detail)
}

func (s Session) retainNativeDetail(report *Report, process ProcessIdentity) bool {
	previous := s.Observations.Native

	return previous != nil && previous.Detail != nil && !nativeEnded(previous) &&
		process.Complete() &&
		previous.Process.Equal(process) &&
		previous.Reporter.Integration == report.Reporter.Integration &&
		s.Presence() != PresenceGone
}

func validDetail(detail *ActivityDetail, activity *Activity) bool {
	return detail == nil || *detail == "" || activity != nil && detail.ValidFor(*activity)
}

func validDetailEvidence(detail *DetailEvidence, activity *Activity) bool {
	return detail == nil ||
		activity != nil && detail.Value.ValidFor(*activity) && !detail.ObservedAt.IsZero()
}

func validStateDetailValue(detail *StateDetail, activity Activity, ok bool) bool {
	if detail == nil {
		return true
	}

	if !hasDetailActivityValue(activity, ok) || !optionalAuthorityValid(detail.Authority) {
		return false
	}

	if detail.Value != "" && !detail.Value.ValidFor(activity) {
		return false
	}

	switch detail.Quality {
	case DetailQualityCurrent, DetailQualityStale:
		return detail.Value != "" && !detail.ObservedAt.IsZero() && detail.Authority != ""
	case DetailQualityMissing, DetailQualityUnsupported:
		return detail.ObservedAt.IsZero() &&
			(detail.Value == "" || detail.Value == ActivityDetailGeneral)
	}

	return false
}

func (s *MemoryStore) detailsCurrentLocked() bool {
	var now time.Time

	for _, stored := range s.snapshot.Sessions {
		activity, ok := stored.activityValue()
		if stored.Presence() != PresenceLive || !hasDetailActivityValue(activity, ok) {
			if stored.Detail != nil {
				return false
			}

			continue
		}

		if now.IsZero() {
			now = s.now().UTC()
		}

		session := stored
		session.resolveDetail(s.reducer.rules.Policy(session.Harness), now)

		if !stateDetailEqual(stored.Detail, session.Detail) {
			return false
		}
	}

	return true
}

func (s *MemoryStore) hasAgingDetailLocked() bool {
	for _, stored := range s.snapshot.Sessions {
		if stored.Presence() != PresenceLive || stored.Detail == nil {
			continue
		}

		if stored.Detail.Quality == DetailQualityCurrent &&
			stored.Detail.Authority != AuthorityTerminal {
			return true
		}
	}

	return false
}

func (s *MemoryStore) refreshDetailsLocked() {
	var (
		candidate snapshot
		changes   []Change
		now       time.Time
	)

	for id, stored := range s.snapshot.Sessions {
		activity, ok := stored.activityValue()
		if stored.Presence() != PresenceLive || !hasDetailActivityValue(activity, ok) {
			if stored.Detail == nil {
				continue
			}
		}

		if now.IsZero() {
			now = s.now().UTC()
		}

		session := stored
		session.resolveDetail(s.reducer.rules.Policy(session.Harness), now)

		if stateDetailEqual(stored.Detail, session.Detail) {
			continue
		}

		if candidate.Sessions == nil {
			candidate = cloneRegistrySnapshotForMutation(s.snapshot)
		}

		candidate.Sessions[id] = session
		changes = append(changes, Change{ID: id, Removed: false})
	}

	if len(changes) > 0 {
		s.acceptUnjournaledLocked(candidate, changes)
	}
}

func validReportDetail(report Report) bool {
	if !validDetail(report.Detail, report.Activity) {
		return false
	}

	return report.DetailObservedAt == nil ||
		report.Detail != nil && *report.Detail != "" && !report.DetailObservedAt.IsZero()
}

func optionalAuthorityValid(
	authority Authority,
) bool {
	return authority == "" || authority.Valid()
}
