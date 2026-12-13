package reducers

import (
	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// BuildqState is the canonical reducer state for topic `buildq`.
type BuildqState struct {
	BaseState
	Jobs   []BuildJobRecord  `json:"jobs"`
	Status *QueueStatusState `json:"status"`
}

// ProtocolBase returns the embedded protocol state.
func (s BuildqState) ProtocolBase() BaseState { return s.BaseState }

// NewBuildqState creates an empty initial BuildqState for topic `buildq`.
func NewBuildqState() BuildqState {
	return BuildqState{
		BaseState: BaseState{Topic: "buildq"},
		Jobs:      []BuildJobRecord{},
	}
}

// Clone returns a deep copy of BuildqState.
func (s BuildqState) Clone() BuildqState {
	return BuildqState{
		BaseState: s.BaseState,
		Jobs:      cloneBuildJobs(s.Jobs),
		Status:    cloneQueueStatus(s.Status),
	}
}

// ReduceBuildq is the pure reference reducer for the `buildq` topic.
func ReduceBuildq(prev BuildqState, frame *guildhallv1.ServerFrame) BuildqState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceBuildqSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceBuildqEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceBuildqEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicBuildq)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func reduceBuildqSnapshot(prev BuildqState, snap *guildhallv1.Snapshot) BuildqState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicBuildq) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	bs, ok := snap.GetState().(*guildhallv1.Snapshot_Buildq)
	if !ok || bs.Buildq == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := bs.Buildq
	next := NewBuildqState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	for _, j := range data.GetJobs() {
		next.Jobs = append(next.Jobs, buildJobFromProto(j))
	}
	next.Status = queueStatusFromProto(data.GetStatus())
	return next
}

func countActiveQueuedJobs(jobs []BuildJobRecord) int32 {
	var n int32
	for _, j := range jobs {
		switch j.State {
		case guildhallv1.JobState_JOB_STATE_QUEUED.String(),
			guildhallv1.JobState_JOB_STATE_HELD.String(),
			guildhallv1.JobState_JOB_STATE_PREPARING.String():
			n++
		}
	}
	return n
}

func ensureQueueStatus(s *BuildqState) *QueueStatusState {
	if s.Status == nil {
		s.Status = &QueueStatusState{}
	}
	return s.Status
}

func reduceBuildqEvent(prev BuildqState, ev *guildhallv1.Event) BuildqState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicBuildq) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_BuildqChanged:
		if p.BuildqChanged != nil {
			jobs := make([]BuildJobRecord, 0, len(p.BuildqChanged.GetJobs()))
			for _, j := range p.BuildqChanged.GetJobs() {
				jobs = append(jobs, buildJobFromProto(j))
			}
			next.Jobs = jobs
			if p.BuildqChanged.GetStatus() != nil {
				next.Status = queueStatusFromProto(p.BuildqChanged.GetStatus())
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobRouted:
		if p.BuildJobRouted != nil {
			if j := findThreadJob(next.Jobs, p.BuildJobRouted.GetJobId()); j != nil {
				applyBuildJobRouted(j, p.BuildJobRouted)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobManualWindow:
		if p.BuildJobManualWindow != nil {
			st := ensureQueueStatus(&next)
			st.ManualWindow = manualWindowFromProto(p.BuildJobManualWindow.GetManualWindow())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobQueued:
		if p.BuildJobQueued != nil {
			var existing *BuildJobRecord
			if p.BuildJobQueued.GetJob() != nil {
				existing = findThreadJob(next.Jobs, p.BuildJobQueued.GetJob().GetId())
			}
			rec := applyBuildJobPayload(existing, p.BuildJobQueued, "build.job.queued")
			next.Jobs = upsertThreadJob(next.Jobs, rec)
			ensureQueueStatus(&next).Length = countActiveQueuedJobs(next.Jobs)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobPosition:
		if p.BuildJobPosition != nil {
			var existing *BuildJobRecord
			if p.BuildJobPosition.GetJob() != nil {
				existing = findThreadJob(next.Jobs, p.BuildJobPosition.GetJob().GetId())
			}
			rec := applyBuildJobPayload(existing, p.BuildJobPosition, "build.job.position")
			next.Jobs = upsertThreadJob(next.Jobs, rec)
			ensureQueueStatus(&next).Length = countActiveQueuedJobs(next.Jobs)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobStarted:
		if p.BuildJobStarted != nil {
			var existing *BuildJobRecord
			if p.BuildJobStarted.GetJob() != nil {
				existing = findThreadJob(next.Jobs, p.BuildJobStarted.GetJob().GetId())
			}
			rec := applyBuildJobPayload(existing, p.BuildJobStarted, "build.job.started")
			next.Jobs = upsertThreadJob(next.Jobs, rec)
			st := ensureQueueStatus(&next)
			st.RunningJobID = rec.ID
			st.Length = countActiveQueuedJobs(next.Jobs)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobProgress:
		if p.BuildJobProgress != nil {
			var existing *BuildJobRecord
			if p.BuildJobProgress.GetJob() != nil {
				existing = findThreadJob(next.Jobs, p.BuildJobProgress.GetJob().GetId())
			}
			rec := applyBuildJobPayload(existing, p.BuildJobProgress, "build.job.progress")
			next.Jobs = upsertThreadJob(next.Jobs, rec)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobEnded:
		if p.BuildJobEnded != nil {
			var existing *BuildJobRecord
			if p.BuildJobEnded.GetJob() != nil {
				existing = findThreadJob(next.Jobs, p.BuildJobEnded.GetJob().GetId())
			}
			rec := applyBuildJobPayload(existing, p.BuildJobEnded, "build.job.ended")
			next.Jobs = upsertThreadJob(next.Jobs, rec)
			st := ensureQueueStatus(&next)
			if st.RunningJobID == rec.ID {
				st.RunningJobID = ""
			}
			st.Length = countActiveQueuedJobs(next.Jobs)
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
