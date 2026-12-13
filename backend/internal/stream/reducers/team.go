package reducers

import (
	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// TeamState is the canonical reducer state for topic `team`.
type TeamState struct {
	BaseState
	Date         string   `json:"date"`
	MemberIDs    []string `json:"member_ids"`
	ActiveNow    int32    `json:"active_now"`
	TurnsToday   int32    `json:"turns_today"`
	JobsToday    int32    `json:"jobs_today"`
	NeedsRefresh bool     `json:"needs_refresh"`
}

// ProtocolBase returns the embedded protocol state.
func (s TeamState) ProtocolBase() BaseState { return s.BaseState }

// NewTeamState creates an empty initial TeamState for topic `team`.
func NewTeamState() TeamState {
	return TeamState{
		BaseState: BaseState{Topic: "team"},
		MemberIDs: []string{},
	}
}

// Clone returns a deep copy of TeamState.
func (s TeamState) Clone() TeamState {
	cp := s
	cp.MemberIDs = cloneStrings(s.MemberIDs)
	return cp
}

// ReduceTeam is the pure reference reducer for the `team` topic.
func ReduceTeam(prev TeamState, frame *guildhallv1.ServerFrame) TeamState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceTeamSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceTeamEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceTeamEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicTeam)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func reduceTeamSnapshot(prev TeamState, snap *guildhallv1.Snapshot) TeamState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicTeam) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ts, ok := snap.GetState().(*guildhallv1.Snapshot_Team)
	if !ok || ts.Team == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := ts.Team
	next := NewTeamState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Date = data.GetDate()
	next.MemberIDs = cloneStrings(data.GetMemberIds())
	next.ActiveNow = data.GetActiveNow()
	next.TurnsToday = data.GetTurnsToday()
	next.JobsToday = data.GetJobsToday()
	next.NeedsRefresh = false
	return next
}

func reduceTeamEvent(prev TeamState, ev *guildhallv1.Event) TeamState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicTeam) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_TeamChanged:
		if p.TeamChanged != nil && p.TeamChanged.GetDate() != "" {
			next.Date = p.TeamChanged.GetDate()
		}
		next.NeedsRefresh = true
		next.LastOutcome = OutcomeApplied
	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
