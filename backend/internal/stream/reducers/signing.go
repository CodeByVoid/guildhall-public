package reducers

import (
	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// SigningState is the canonical reducer state for topic `signing` (R16, ADR 0014).
type SigningState struct {
	BaseState
	Pin          *DevinfoPinRecord        `json:"pin"`
	Expiries     []CredentialExpiryRecord `json:"expiries"`
	RecentEvents []SigningEventRecord     `json:"recent_events"`
}

// ProtocolBase returns the embedded protocol state.
func (s SigningState) ProtocolBase() BaseState { return s.BaseState }

// NewSigningState creates an empty initial SigningState for topic `signing`.
func NewSigningState() SigningState {
	return SigningState{
		BaseState:    BaseState{Topic: "signing"},
		Expiries:     []CredentialExpiryRecord{},
		RecentEvents: []SigningEventRecord{},
	}
}

// Clone returns a deep copy of SigningState.
func (s SigningState) Clone() SigningState {
	cp := SigningState{
		BaseState:    s.BaseState,
		Expiries:     make([]CredentialExpiryRecord, 0, len(s.Expiries)),
		RecentEvents: make([]SigningEventRecord, 0, len(s.RecentEvents)),
	}
	if s.Pin != nil {
		p := *s.Pin
		p.PinnedBy = cloneMemberRef(p.PinnedBy)
		cp.Pin = &p
	}
	for _, e := range s.Expiries {
		e.ExpiresAt = cloneInt64Ptr(e.ExpiresAt)
		cp.Expiries = append(cp.Expiries, e)
	}
	for _, ev := range s.RecentEvents {
		ev.Initiator = cloneMemberRef(ev.Initiator)
		ev.Files = cloneStrings(ev.Files)
		cp.RecentEvents = append(cp.RecentEvents, ev)
	}
	return cp
}

// ReduceSigning is the pure reference reducer for the `signing` topic.
func ReduceSigning(prev SigningState, frame *guildhallv1.ServerFrame) SigningState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceSigningSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceSigningEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceSigningEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicSigning)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func devinfoPinFromProto(p *guildhallv1.DevinfoPin) *DevinfoPinRecord {
	if p == nil {
		return nil
	}
	return &DevinfoPinRecord{
		CommitSHA:   p.GetCommitSha(),
		PinnedBy:    memberRefFromProto(p.GetPinnedBy()),
		PinnedAt:    p.GetPinnedAt(),
		VerifyJobID: p.GetVerifyJobId(),
	}
}

func credentialExpiryFromProto(c *guildhallv1.CredentialExpiry) CredentialExpiryRecord {
	if c == nil {
		return CredentialExpiryRecord{}
	}
	return CredentialExpiryRecord{
		ID:        c.GetId(),
		Kind:      c.GetKind(),
		Path:      c.GetPath(),
		AppKey:    c.GetAppKey(),
		Platform:  c.GetPlatform().String(),
		ExpiresAt: cloneInt64Ptr(c.ExpiresAt),
		Level:     c.GetLevel().String(),
	}
}

func signingEventFromProto(e *guildhallv1.SigningEvent) SigningEventRecord {
	if e == nil {
		return SigningEventRecord{Files: []string{}}
	}
	return SigningEventRecord{
		ID:        e.GetId(),
		JobID:     e.GetJobId(),
		Initiator: memberRefFromProto(e.GetInitiator()),
		CommitSHA: e.GetCommitSha(),
		Files:     cloneStrings(e.GetFiles()),
		Purpose:   e.GetPurpose(),
		Result:    e.GetResult(),
		At:        e.GetAt(),
	}
}

func reduceSigningSnapshot(prev SigningState, snap *guildhallv1.Snapshot) SigningState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicSigning) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ss, ok := snap.GetState().(*guildhallv1.Snapshot_Signing)
	if !ok || ss.Signing == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := ss.Signing
	next := NewSigningState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Pin = devinfoPinFromProto(data.GetPin())
	for _, c := range data.GetExpiries() {
		next.Expiries = append(next.Expiries, credentialExpiryFromProto(c))
	}
	for _, e := range data.GetRecentEvents() {
		next.RecentEvents = append(next.RecentEvents, signingEventFromProto(e))
	}
	return next
}

func reduceSigningEvent(prev SigningState, ev *guildhallv1.Event) SigningState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicSigning) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_SigningEvent:
		if p.SigningEvent != nil && p.SigningEvent.GetEvent() != nil {
			rec := signingEventFromProto(p.SigningEvent.GetEvent())
			found := false
			for i := range next.RecentEvents {
				if next.RecentEvents[i].ID == rec.ID {
					next.RecentEvents[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.RecentEvents = append(next.RecentEvents, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SigningExpiryAlert:
		if p.SigningExpiryAlert != nil && p.SigningExpiryAlert.GetCredential() != nil {
			rec := credentialExpiryFromProto(p.SigningExpiryAlert.GetCredential())
			found := false
			for i := range next.Expiries {
				if next.Expiries[i].ID == rec.ID {
					next.Expiries[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.Expiries = append(next.Expiries, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
