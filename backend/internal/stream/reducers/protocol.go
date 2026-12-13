package reducers

import (
	"bytes"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// TopicState is implemented by every topic's canonical reducer state.
type TopicState interface {
	ProtocolBase() BaseState
}

// checkTopicMatch reports whether an incoming topic string belongs to the reducer's topic.
// An empty current topic accepts any concrete topic of the expected TopicKind.
func checkTopicMatch(currentTopic, incomingTopic string, kind TopicKind) bool {
	if incomingTopic == "" {
		return false
	}
	inKind, ok := TopicKindOf(incomingTopic)
	if !ok || inKind != kind {
		return false
	}
	if currentTopic == "" {
		return true
	}
	return currentTopic == incomingTopic
}

// eventGate evaluates the Dev Plan §2.4 sequencing, duplicate, gap and resync rules for an Event.
// When proceed is true, the caller applies the payload and records OutcomeApplied or
// OutcomeUnknownEvent; BaseState.LastSeq is already updated to ev.Seq.
// When proceed is false, BaseState is updated with the exact rejection outcome and the caller must
// return without modifying domain state.
func eventGate(base *BaseState, ev *guildhallv1.Event, kind TopicKind) (proceed bool) {
	if ev == nil || !checkTopicMatch(base.Topic, ev.GetTopic(), kind) {
		base.LastOutcome = OutcomeIgnoredTopic
		return false
	}
	seq := ev.GetSeq()
	if seq <= 0 {
		base.LastOutcome = OutcomeIgnored
		return false
	}
	if base.NeedsResync && base.ResyncReason != "gap" {
		// Server demanded a full resync (from_seq 0); discard events until Snapshot arrives.
		base.LastOutcome = OutcomeAwaitingResync
		return false
	}
	if seq <= base.LastSeq {
		base.LastOutcome = OutcomeDuplicate
		return false
	}
	if seq != base.LastSeq+1 {
		// Gap detected (§2.4 Gap rule): discard frame and request re-subscribe from last good seq.
		base.NeedsResync = true
		base.ResyncReason = "gap"
		base.ResyncFromSeq = base.LastSeq
		base.LastOutcome = OutcomeGap
		return false
	}
	// Exact next seq (including gap replay recovery when seq == LastSeq+1).
	if base.Topic == "" {
		base.Topic = ev.GetTopic()
	}
	base.LastSeq = seq
	base.NeedsResync = false
	base.ResyncReason = ""
	base.ResyncFromSeq = 0
	return true
}

// applyResyncFrame applies a Resync frame to BaseState per Dev Plan §2.4 (must re-subscribe with
// from_seq 0).
func applyResyncFrame(base *BaseState, r *guildhallv1.Resync, kind TopicKind) {
	if r == nil || !checkTopicMatch(base.Topic, r.GetTopic(), kind) {
		base.LastOutcome = OutcomeIgnoredTopic
		return
	}
	if base.Topic == "" {
		base.Topic = r.GetTopic()
	}
	reason := r.GetReason()
	if reason == "" {
		reason = "resync"
	}
	base.NeedsResync = true
	base.ResyncReason = reason
	base.ResyncFromSeq = 0
	base.LastOutcome = OutcomeResync
}

// resetForSnapshot updates BaseState for an accepted Snapshot frame.
func resetForSnapshot(topic string, seq int64) BaseState {
	return BaseState{
		Topic:         topic,
		LastSeq:       seq,
		HasSnapshot:   true,
		NeedsResync:   false,
		ResyncReason:  "",
		ResyncFromSeq: 0,
		LastOutcome:   OutcomeSnapshot,
	}
}

// reduceBatch folds a Batch frame over its ordered inner events using single-event reduction.
// Stops immediately if any event triggers a gap or awaiting_resync so later frames are discarded.
func reduceBatch[S TopicState](state S, batch *guildhallv1.Batch, applyOne func(S, *guildhallv1.Event) S) S {
	if batch == nil || len(batch.GetEvents()) == 0 {
		return state
	}
	cur := state
	for _, ev := range batch.GetEvents() {
		cur = applyOne(cur, ev)
		out := cur.ProtocolBase().LastOutcome
		if out == OutcomeGap || out == OutcomeAwaitingResync {
			break
		}
	}
	return cur
}

// MarshalFrameProtoJSON serializes a guildhall.v1.ServerFrame into canonical, deterministic proto3
// JSON (camelCase field names, lexicographically sorted object keys, no whitespace randomness).
func MarshalFrameProtoJSON(frame *guildhallv1.ServerFrame) (json.RawMessage, error) {
	raw, err := protojson.MarshalOptions{
		UseProtoNames:   false,
		UseEnumNumbers:  false,
		EmitUnpopulated: false,
	}.Marshal(frame)
	if err != nil {
		return nil, fmt.Errorf("marshal ServerFrame to protojson: %w", err)
	}
	return NormalizeJSON(raw)
}

// UnmarshalFrameProtoJSON decodes a proto3 JSON ServerFrame, discarding unknown fields and unknown
// event payload cases per Dev Plan §2.5 forward-compatibility rules.
func UnmarshalFrameProtoJSON(raw json.RawMessage) (*guildhallv1.ServerFrame, error) {
	frame := &guildhallv1.ServerFrame{}
	err := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}.Unmarshal(raw, frame)
	if err != nil {
		return nil, fmt.Errorf("unmarshal ServerFrame from protojson: %w", err)
	}
	return frame, nil
}

// NormalizeJSON parses JSON preserving exact numeric lexemes and re-encodes it deterministically
// with lexicographically sorted object keys and no trailing newline.
func NormalizeJSON(raw []byte) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("decode JSON for normalization: %w", err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("re-encode normalized JSON: %w", err)
	}
	return json.RawMessage(out), nil
}

// MarshalCanonicalJSON encodes any reducer state into deterministic compact JSON with
// lexicographically sorted object keys at every nesting level.
func MarshalCanonicalJSON(state any) (json.RawMessage, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("marshal canonical state: %w", err)
	}
	return NormalizeJSON(raw)
}

// NewInitialState returns the empty initial state for any TopicKind and concrete topic name.
func NewInitialState(kind TopicKind, topic string) (TopicState, error) {
	switch kind {
	case TopicThread:
		return NewThreadState(topic), nil
	case TopicProject:
		return NewProjectState(topic), nil
	case TopicMe:
		return NewMeState(), nil
	case TopicBuildq:
		return NewBuildqState(), nil
	case TopicJob:
		return NewJobState(topic), nil
	case TopicHub:
		return NewHubState(), nil
	case TopicTeam:
		return NewTeamState(), nil
	case TopicWall:
		return NewWallState(), nil
	case TopicSigning:
		return NewSigningState(), nil
	default:
		return nil, fmt.Errorf("unknown topic kind %q", kind)
	}
}

// Reduce dispatches a ServerFrame to the pure reference reducer matching the state's concrete type.
func Reduce(state TopicState, frame *guildhallv1.ServerFrame) (TopicState, error) {
	switch s := state.(type) {
	case ThreadState:
		return ReduceThread(s, frame), nil
	case ProjectState:
		return ReduceProject(s, frame), nil
	case MeState:
		return ReduceMe(s, frame), nil
	case BuildqState:
		return ReduceBuildq(s, frame), nil
	case JobState:
		return ReduceJob(s, frame), nil
	case HubState:
		return ReduceHub(s, frame), nil
	case TeamState:
		return ReduceTeam(s, frame), nil
	case WallState:
		return ReduceWall(s, frame), nil
	case SigningState:
		return ReduceSigning(s, frame), nil
	default:
		return nil, fmt.Errorf("unsupported reducer state type %T", state)
	}
}
