package reducers

import (
	"slices"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// MeState is the canonical reducer state for topic `me`.
type MeState struct {
	BaseState
	Member             *MemberRecord            `json:"member"`
	Notifications      []NotificationRecord     `json:"notifications"`
	Unread             int32                    `json:"unread"`
	MyJobs             []BuildJobRecord         `json:"my_jobs"`
	MyThreads          []ThreadRecord           `json:"my_threads"`
	Settings           []SettingRecord          `json:"settings"`
	Privacy            *PrivacyRecord           `json:"privacy"`
	SignoffCards       []SignOffRequestRecord   `json:"signoff_cards"`
	PendingTransfer    *OwnershipTransferRecord `json:"pending_transfer"`
	FeatureFlags       map[string]bool          `json:"feature_flags"`
	RoutedAlerts       []AlertRoutedRecord      `json:"routed_alerts"`
	DiagnosticsCount   int32                    `json:"diagnostics_count"`
	NeedsMemberRefresh bool                     `json:"needs_member_refresh"`
}

// ProtocolBase returns the embedded protocol state.
func (s MeState) ProtocolBase() BaseState { return s.BaseState }

// NewMeState creates an empty initial MeState for topic `me`.
func NewMeState() MeState {
	return MeState{
		BaseState:     BaseState{Topic: "me"},
		Notifications: []NotificationRecord{},
		MyJobs:        []BuildJobRecord{},
		MyThreads:     []ThreadRecord{},
		Settings:      []SettingRecord{},
		SignoffCards:  []SignOffRequestRecord{},
		FeatureFlags:  map[string]bool{},
		RoutedAlerts:  []AlertRoutedRecord{},
	}
}

// Clone returns a deep copy of MeState.
func (s MeState) Clone() MeState {
	cp := MeState{
		BaseState:          s.BaseState,
		Member:             cloneMember(s.Member),
		Unread:             s.Unread,
		MyJobs:             cloneBuildJobs(s.MyJobs),
		MyThreads:          make([]ThreadRecord, 0, len(s.MyThreads)),
		Settings:           make([]SettingRecord, 0, len(s.Settings)),
		SignoffCards:       cloneSignOffs(s.SignoffCards),
		PendingTransfer:    cloneOwnershipTransfer(s.PendingTransfer),
		FeatureFlags:       cloneBoolMap(s.FeatureFlags),
		RoutedAlerts:       slices.Clone(s.RoutedAlerts),
		DiagnosticsCount:   s.DiagnosticsCount,
		NeedsMemberRefresh: s.NeedsMemberRefresh,
	}
	if cp.RoutedAlerts == nil {
		cp.RoutedAlerts = []AlertRoutedRecord{}
	}
	cp.Notifications = make([]NotificationRecord, 0, len(s.Notifications))
	for _, n := range s.Notifications {
		n.HeldUntil = cloneInt64Ptr(n.HeldUntil)
		n.Params = cloneStringMap(n.Params)
		cp.Notifications = append(cp.Notifications, n)
	}
	for _, t := range s.MyThreads {
		t.BudgetCapMicro = cloneInt64Ptr(t.BudgetCapMicro)
		cp.MyThreads = append(cp.MyThreads, t)
	}
	for _, st := range s.Settings {
		st.UpdatedAt = cloneInt64Ptr(st.UpdatedAt)
		cp.Settings = append(cp.Settings, st)
	}
	if s.Privacy != nil {
		p := *s.Privacy
		cp.Privacy = &p
	}
	return cp
}

// ReduceMe is the pure reference reducer for the `me` topic.
func ReduceMe(prev MeState, frame *guildhallv1.ServerFrame) MeState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceMeSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceMeEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceMeEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicMe)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func notificationFromProto(n *guildhallv1.Notification) NotificationRecord {
	if n == nil {
		return NotificationRecord{Params: map[string]string{}}
	}
	return NotificationRecord{
		ID:        n.GetId(),
		Kind:      n.GetKind(),
		Ref:       n.GetRef(),
		State:     n.GetState().String(),
		HeldUntil: cloneInt64Ptr(n.HeldUntil),
		At:        n.GetAt(),
		TitleKey:  n.GetTitleKey(),
		Params:    cloneStringMap(n.GetParams()),
		Link:      n.GetLink(),
	}
}

func settingFromProto(st *guildhallv1.Setting) SettingRecord {
	if st == nil {
		return SettingRecord{}
	}
	return SettingRecord{
		Key:         st.GetKey(),
		Scope:       st.GetScope().String(),
		ValueJSON:   st.GetValueJson(),
		DefaultJSON: st.GetDefaultJson(),
		IsSet:       st.GetIsSet(),
		Version:     st.GetVersion(),
		UpdatedBy:   st.GetUpdatedBy(),
		UpdatedAt:   cloneInt64Ptr(st.UpdatedAt),
		EditRole:    st.GetEditRole(),
	}
}

func privacyFromProto(p *guildhallv1.PrivacyState) *PrivacyRecord {
	if p == nil {
		return nil
	}
	return &PrivacyRecord{
		CurrentVersion: p.GetCurrentVersion(),
		AckedVersion:   p.GetAckedVersion(),
		NeedsAck:       p.GetAckedVersion() < p.GetCurrentVersion(),
	}
}

func reduceMeSnapshot(prev MeState, snap *guildhallv1.Snapshot) MeState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicMe) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ms, ok := snap.GetState().(*guildhallv1.Snapshot_Me)
	if !ok || ms.Me == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := ms.Me
	next := NewMeState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Member = memberFromProto(data.GetMember())
	for _, n := range data.GetNotifications() {
		next.Notifications = append(next.Notifications, notificationFromProto(n))
	}
	next.Unread = data.GetUnread()
	for _, j := range data.GetMyJobs() {
		next.MyJobs = append(next.MyJobs, buildJobFromProto(j))
	}
	for _, st := range data.GetSettings() {
		next.Settings = append(next.Settings, settingFromProto(st))
	}
	next.Privacy = privacyFromProto(data.GetPrivacy())
	for _, c := range data.GetSignoffCards() {
		next.SignoffCards = append(next.SignoffCards, signOffFromProto(c))
	}
	next.PendingTransfer = ownershipTransferFromProto(data.GetPendingTransfer())
	return next
}

func upsertNotification(s *MeState, rec NotificationRecord) {
	unreadState := guildhallv1.NotificationState_NOTIFICATION_STATE_UNREAD.String()
	for i := range s.Notifications {
		if s.Notifications[i].ID == rec.ID {
			wasUnread := s.Notifications[i].State == unreadState
			isUnread := rec.State == unreadState
			s.Notifications[i] = rec
			if wasUnread && !isUnread && s.Unread > 0 {
				s.Unread--
			} else if !wasUnread && isUnread {
				s.Unread++
			}
			return
		}
	}
	s.Notifications = append(s.Notifications, rec)
	if rec.State == unreadState {
		s.Unread++
	}
}

func reduceMeEvent(prev MeState, ev *guildhallv1.Event) MeState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicMe) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_PrivacyNoticePublished:
		if p.PrivacyNoticePublished != nil {
			if next.Privacy == nil {
				next.Privacy = &PrivacyRecord{}
			}
			next.Privacy.CurrentVersion = p.PrivacyNoticePublished.GetVersion()
			next.Privacy.NeedsAck = next.Privacy.AckedVersion < next.Privacy.CurrentVersion
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_PrivacyAcked:
		if p.PrivacyAcked != nil {
			if next.Member == nil || p.PrivacyAcked.GetMemberId() == "" || p.PrivacyAcked.GetMemberId() == next.Member.ID {
				if next.Privacy == nil {
					next.Privacy = &PrivacyRecord{}
				}
				if p.PrivacyAcked.GetVersion() > next.Privacy.AckedVersion {
					next.Privacy.AckedVersion = p.PrivacyAcked.GetVersion()
				}
				next.Privacy.NeedsAck = next.Privacy.AckedVersion < next.Privacy.CurrentVersion
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertRouted:
		if p.AlertRouted != nil {
			rec := AlertRoutedRecord{
				AlertID:         p.AlertRouted.GetAlertId(),
				EscalationLevel: p.AlertRouted.GetEscalationLevel(),
			}
			found := false
			for i := range next.RoutedAlerts {
				if next.RoutedAlerts[i].AlertID == rec.AlertID {
					next.RoutedAlerts[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.RoutedAlerts = append(next.RoutedAlerts, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DiagnosticsChanged:
		if p.DiagnosticsChanged != nil {
			next.DiagnosticsCount = p.DiagnosticsChanged.GetCount()
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SigningCard:
		if p.SigningCard != nil && p.SigningCard.GetRequest() != nil {
			upsertSignOff(&next.SignoffCards, signOffFromProto(p.SigningCard.GetRequest()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ReleaseSignoffRequested:
		if p.ReleaseSignoffRequested != nil && p.ReleaseSignoffRequested.GetRequest() != nil {
			upsertSignOff(&next.SignoffCards, signOffFromProto(p.ReleaseSignoffRequested.GetRequest()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ReleaseSignoffUpdated:
		if p.ReleaseSignoffUpdated != nil && p.ReleaseSignoffUpdated.GetRequest() != nil {
			upsertSignOff(&next.SignoffCards, signOffFromProto(p.ReleaseSignoffUpdated.GetRequest()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_NotificationAdded:
		if p.NotificationAdded != nil && p.NotificationAdded.GetNotification() != nil {
			upsertNotification(&next, notificationFromProto(p.NotificationAdded.GetNotification()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_NotificationUpdated:
		if p.NotificationUpdated != nil && p.NotificationUpdated.GetNotification() != nil {
			upsertNotification(&next, notificationFromProto(p.NotificationUpdated.GetNotification()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_FlagsChanged:
		if p.FlagsChanged != nil {
			next.FeatureFlags = cloneBoolMap(p.FlagsChanged.GetFlags())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_RoleGranted:
		if p.RoleGranted != nil && p.RoleGranted.GetGrant() != nil {
			grant := roleGrantFromProto(p.RoleGranted.GetGrant())
			if next.Member != nil {
				key := roleGrantKey(grant)
				found := false
				for i := range next.Member.Roles {
					if roleGrantKey(next.Member.Roles[i]) == key {
						next.Member.Roles[i] = grant
						found = true
						break
					}
				}
				if !found {
					next.Member.Roles = append(next.Member.Roles, grant)
				}
			}
			next.NeedsMemberRefresh = true
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_RoleRevoked:
		if p.RoleRevoked != nil && p.RoleRevoked.GetGrant() != nil {
			key := roleGrantKey(roleGrantFromProto(p.RoleRevoked.GetGrant()))
			if next.Member != nil {
				rem := make([]RoleGrantRecord, 0, len(next.Member.Roles))
				for _, g := range next.Member.Roles {
					if roleGrantKey(g) != key {
						rem = append(rem, g)
					}
				}
				next.Member.Roles = rem
			}
			next.NeedsMemberRefresh = true
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_OwnershipTransferStarted:
		if p.OwnershipTransferStarted != nil {
			next.PendingTransfer = ownershipTransferFromProto(p.OwnershipTransferStarted.GetTransfer())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_OwnershipTransferred:
		if p.OwnershipTransferred != nil {
			tr := ownershipTransferFromProto(p.OwnershipTransferred.GetTransfer())
			next.PendingTransfer = tr
			if next.Member != nil && tr != nil {
				if tr.To != nil && tr.To.MemberID == next.Member.ID {
					next.Member.IsOwner = true
				} else if tr.From != nil && tr.From.MemberID == next.Member.ID {
					next.Member.IsOwner = false
				}
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SettingChanged:
		if p.SettingChanged != nil {
			at := ev.GetAt()
			sc := p.SettingChanged
			scope := sc.GetScope().String()
			found := false
			for i := range next.Settings {
				if next.Settings[i].Key == sc.GetKey() && next.Settings[i].Scope == scope {
					next.Settings[i].ValueJSON = sc.GetNewJson()
					next.Settings[i].IsSet = true
					next.Settings[i].Version = sc.GetVersion()
					next.Settings[i].UpdatedBy = sc.GetBy()
					next.Settings[i].UpdatedAt = &at
					found = true
					break
				}
			}
			if !found {
				next.Settings = append(next.Settings, SettingRecord{
					Key:       sc.GetKey(),
					Scope:     scope,
					ValueJSON: sc.GetNewJson(),
					IsSet:     true,
					Version:   sc.GetVersion(),
					UpdatedBy: sc.GetBy(),
					UpdatedAt: &at,
				})
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobQueued:
		if p.BuildJobQueued != nil {
			var existing *BuildJobRecord
			if p.BuildJobQueued.GetJob() != nil {
				existing = findThreadJob(next.MyJobs, p.BuildJobQueued.GetJob().GetId())
			}
			next.MyJobs = upsertThreadJob(next.MyJobs, applyBuildJobPayload(existing, p.BuildJobQueued, "build.job.queued"))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobPosition:
		if p.BuildJobPosition != nil {
			var existing *BuildJobRecord
			if p.BuildJobPosition.GetJob() != nil {
				existing = findThreadJob(next.MyJobs, p.BuildJobPosition.GetJob().GetId())
			}
			next.MyJobs = upsertThreadJob(next.MyJobs, applyBuildJobPayload(existing, p.BuildJobPosition, "build.job.position"))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobStarted:
		if p.BuildJobStarted != nil {
			var existing *BuildJobRecord
			if p.BuildJobStarted.GetJob() != nil {
				existing = findThreadJob(next.MyJobs, p.BuildJobStarted.GetJob().GetId())
			}
			next.MyJobs = upsertThreadJob(next.MyJobs, applyBuildJobPayload(existing, p.BuildJobStarted, "build.job.started"))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobProgress:
		if p.BuildJobProgress != nil {
			var existing *BuildJobRecord
			if p.BuildJobProgress.GetJob() != nil {
				existing = findThreadJob(next.MyJobs, p.BuildJobProgress.GetJob().GetId())
			}
			next.MyJobs = upsertThreadJob(next.MyJobs, applyBuildJobPayload(existing, p.BuildJobProgress, "build.job.progress"))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobEnded:
		if p.BuildJobEnded != nil {
			var existing *BuildJobRecord
			if p.BuildJobEnded.GetJob() != nil {
				existing = findThreadJob(next.MyJobs, p.BuildJobEnded.GetJob().GetId())
			}
			next.MyJobs = upsertThreadJob(next.MyJobs, applyBuildJobPayload(existing, p.BuildJobEnded, "build.job.ended"))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobRouted:
		if p.BuildJobRouted != nil {
			if j := findThreadJob(next.MyJobs, p.BuildJobRouted.GetJobId()); j != nil {
				applyBuildJobRouted(j, p.BuildJobRouted)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadUpdated:
		if p.ThreadUpdated != nil && p.ThreadUpdated.GetThread() != nil {
			next.MyThreads = upsertProjectThread(next.MyThreads, *threadFromProto(p.ThreadUpdated.GetThread()))
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
