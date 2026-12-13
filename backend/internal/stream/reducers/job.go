package reducers

import (
	"encoding/base64"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// JobState is the canonical reducer state for topic `job:<id>`.
type JobState struct {
	BaseState
	Job           *BuildJobRecord `json:"job"`
	LogTailBase64 string          `json:"log_tail_base64"`
	LogOffset     int64           `json:"log_offset"`
	LogNextOffset int64           `json:"log_next_offset"`
}

// ProtocolBase returns the embedded protocol state.
func (s JobState) ProtocolBase() BaseState { return s.BaseState }

// NewJobState creates an empty initial JobState for the given concrete `job:<id>` topic.
func NewJobState(topic string) JobState {
	return JobState{
		BaseState: BaseState{Topic: topic},
	}
}

// Clone returns a deep copy of JobState.
func (s JobState) Clone() JobState {
	cp := s
	if s.Job != nil {
		j := cloneBuildJob(*s.Job)
		cp.Job = &j
	}
	return cp
}

// ReduceJob is the pure reference reducer for `job:<id>` topics.
func ReduceJob(prev JobState, frame *guildhallv1.ServerFrame) JobState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceJobSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceJobEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceJobEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicJob)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func reduceJobSnapshot(prev JobState, snap *guildhallv1.Snapshot) JobState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicJob) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	js, ok := snap.GetState().(*guildhallv1.Snapshot_Job)
	if !ok || js.Job == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := js.Job
	next := NewJobState(snap.GetTopic())
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	if data.GetJob() != nil {
		j := buildJobFromProto(data.GetJob())
		next.Job = &j
	}
	raw := data.GetLogTail()
	next.LogTailBase64 = base64.StdEncoding.EncodeToString(raw)
	next.LogOffset = data.GetLogOffset()
	next.LogNextOffset = data.GetLogOffset() + int64(len(raw))
	return next
}

func reduceJobEvent(prev JobState, ev *guildhallv1.Event) JobState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicJob) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_JobLog:
		if p.JobLog != nil {
			chunk := p.JobLog.GetData()
			offset := p.JobLog.GetOffset()
			existing, _ := base64.StdEncoding.DecodeString(next.LogTailBase64)
			if len(existing) == 0 && next.LogNextOffset == 0 {
				next.LogOffset = offset
				existing = append(existing, chunk...)
				next.LogNextOffset = offset + int64(len(chunk))
			} else if offset == next.LogNextOffset {
				existing = append(existing, chunk...)
				next.LogNextOffset = offset + int64(len(chunk))
			} else if offset < next.LogNextOffset {
				overlap := next.LogNextOffset - offset
				if overlap < int64(len(chunk)) {
					existing = append(existing, chunk[overlap:]...)
					next.LogNextOffset = offset + int64(len(chunk))
				}
			} else {
				existing = append(existing, chunk...)
				next.LogNextOffset = offset + int64(len(chunk))
			}
			next.LogTailBase64 = base64.StdEncoding.EncodeToString(existing)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobQueued:
		if p.BuildJobQueued != nil {
			rec := applyBuildJobPayload(next.Job, p.BuildJobQueued, "build.job.queued")
			next.Job = &rec
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobPosition:
		if p.BuildJobPosition != nil {
			rec := applyBuildJobPayload(next.Job, p.BuildJobPosition, "build.job.position")
			next.Job = &rec
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobStarted:
		if p.BuildJobStarted != nil {
			rec := applyBuildJobPayload(next.Job, p.BuildJobStarted, "build.job.started")
			next.Job = &rec
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobProgress:
		if p.BuildJobProgress != nil {
			rec := applyBuildJobPayload(next.Job, p.BuildJobProgress, "build.job.progress")
			next.Job = &rec
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobEnded:
		if p.BuildJobEnded != nil {
			rec := applyBuildJobPayload(next.Job, p.BuildJobEnded, "build.job.ended")
			next.Job = &rec
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobRouted:
		if p.BuildJobRouted != nil && next.Job != nil {
			applyBuildJobRouted(next.Job, p.BuildJobRouted)
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
