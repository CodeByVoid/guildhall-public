package reducers

import (
	"slices"
	"strings"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// HubState is the canonical reducer state for topic `hub` (plus connection-wide HubStatus frames).
type HubState struct {
	BaseState
	Status                 *HubStatusState               `json:"status"`
	HeaderIndicator        HeaderIndicatorState          `json:"header_indicator"`
	OpenAlerts             []AlertRecord                 `json:"open_alerts"`
	OnDuty                 *OnDutyNowState               `json:"on_duty"`
	Nodes                  []BuildNodeRecord             `json:"nodes"`
	NodesCount             int32                         `json:"nodes_count"`
	PendingTwoPerson       []TwoPersonRequestRecord      `json:"pending_two_person"`
	Guards                 map[string]HubGuardState      `json:"guards"`
	MissedSchedules        []MissedJobRefState           `json:"missed_schedules"`
	Members                []MemberRecord                `json:"members"`
	Roles                  []RoleGrantRecord             `json:"roles"`
	OwnershipTransfer      *OwnershipTransferRecord      `json:"ownership_transfer"`
	Handovers              []HandoverRecord              `json:"handovers"`
	WindowSetting          *WindowChangedRecord          `json:"window_setting"`
	Storage                *StorageStatusRecord          `json:"storage"`
	Tests                  []TestRecord                  `json:"tests"`
	CloudRunners           []CloudRunnerRecord           `json:"cloud_runners"`
	Settings               []SettingChangedRecord        `json:"settings"`
	ClientErrorsCount      int32                         `json:"client_errors_count"`
	RecentPrivacyAcks      []PrivacyAckRecord            `json:"recent_privacy_acks"`
	WindowsSigningProvider *WindowsSigningProviderRecord `json:"windows_signing_provider"`
	DeveloperAccounts      []DeveloperAccountRecord      `json:"developer_accounts"`
	DevinfoRemote          *DevinfoRemoteRecord          `json:"devinfo_remote"`
	Checklists             []ChecklistRunRecord          `json:"checklists"`
}

// ProtocolBase returns the embedded protocol state.
func (s HubState) ProtocolBase() BaseState { return s.BaseState }

// NewHubState creates an empty initial HubState for topic `hub`.
func NewHubState() HubState {
	return HubState{
		BaseState: BaseState{Topic: "hub"},
		HeaderIndicator: HeaderIndicatorState{
			AffectsMe: []string{},
		},
		OpenAlerts:        []AlertRecord{},
		Nodes:             []BuildNodeRecord{},
		PendingTwoPerson:  []TwoPersonRequestRecord{},
		Guards:            map[string]HubGuardState{},
		MissedSchedules:   []MissedJobRefState{},
		Members:           []MemberRecord{},
		Roles:             []RoleGrantRecord{},
		Handovers:         []HandoverRecord{},
		Tests:             []TestRecord{},
		CloudRunners:      []CloudRunnerRecord{},
		Settings:          []SettingChangedRecord{},
		RecentPrivacyAcks: []PrivacyAckRecord{},
		DeveloperAccounts: []DeveloperAccountRecord{},
		Checklists:        []ChecklistRunRecord{},
	}
}

// Clone returns a deep copy of HubState.
func (s HubState) Clone() HubState {
	cp := HubState{
		BaseState:         s.BaseState,
		Status:            cloneHubStatus(s.Status),
		HeaderIndicator:   cloneHeaderIndicator(s.HeaderIndicator),
		OpenAlerts:        cloneAlerts(s.OpenAlerts),
		OnDuty:            cloneOnDutyNow(s.OnDuty),
		Nodes:             cloneBuildNodes(s.Nodes),
		NodesCount:        s.NodesCount,
		PendingTwoPerson:  cloneTwoPersonRequests(s.PendingTwoPerson),
		Guards:            make(map[string]HubGuardState, len(s.Guards)),
		MissedSchedules:   slices.Clone(s.MissedSchedules),
		Members:           make([]MemberRecord, 0, len(s.Members)),
		Roles:             cloneRoleGrants(s.Roles),
		OwnershipTransfer: cloneOwnershipTransfer(s.OwnershipTransfer),
		Handovers:         cloneHandovers(s.Handovers),
		WindowSetting:     cloneWindowChanged(s.WindowSetting),
		Storage:           cloneStorageStatus(s.Storage),
		Tests:             cloneTests(s.Tests),
		CloudRunners:      cloneCloudRunners(s.CloudRunners),
		Settings:          slices.Clone(s.Settings),
		ClientErrorsCount: s.ClientErrorsCount,
		RecentPrivacyAcks: slices.Clone(s.RecentPrivacyAcks),
		DeveloperAccounts: cloneDeveloperAccounts(s.DeveloperAccounts),
		Checklists:        cloneChecklists(s.Checklists),
	}
	for k, v := range s.Guards {
		cp.Guards[k] = v
	}
	if cp.MissedSchedules == nil {
		cp.MissedSchedules = []MissedJobRefState{}
	}
	for i := range s.Members {
		cp.Members = append(cp.Members, *cloneMember(&s.Members[i]))
	}
	if cp.Settings == nil {
		cp.Settings = []SettingChangedRecord{}
	}
	if cp.RecentPrivacyAcks == nil {
		cp.RecentPrivacyAcks = []PrivacyAckRecord{}
	}
	if s.WindowsSigningProvider != nil {
		w := *s.WindowsSigningProvider
		w.CertExpiresAt = cloneInt64Ptr(w.CertExpiresAt)
		w.LastTest = cloneTestResult(w.LastTest)
		if w.Config != nil {
			cfg := *w.Config
			w.Config = &cfg
		}
		cp.WindowsSigningProvider = &w
	}
	if s.DevinfoRemote != nil {
		d := *s.DevinfoRemote
		if d.TeamMirror != nil {
			tm := *d.TeamMirror
			d.TeamMirror = &tm
		}
		d.DriftLines = cloneStrings(d.DriftLines)
		d.DriftReportedAt = cloneInt64Ptr(d.DriftReportedAt)
		d.LastTest = cloneTestResult(d.LastTest)
		cp.DevinfoRemote = &d
	}
	return cp
}

// degradedPriority returns the Dev Plan §2.7 / Master Plan C2 header indicator priority rank
// (lower rank wins).
func degradedPriority(kind string) int {
	switch kind {
	case guildhallv1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE.String():
		return 1
	case guildhallv1.DegradedKind_DEGRADED_KIND_ON_BATTERY.String():
		return 2
	case guildhallv1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE.String():
		return 3
	case guildhallv1.DegradedKind_DEGRADED_KIND_DISK_LOW.String():
		return 4
	case guildhallv1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED.String():
		return 5
	case guildhallv1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE.String():
		return 6
	default:
		return 99
	}
}

func sortDegradedKinds(kinds []string) []string {
	seen := make(map[string]bool, len(kinds))
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if k == "" || k == guildhallv1.DegradedKind_DEGRADED_KIND_UNSPECIFIED.String() || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b string) int {
		pa, pb := degradedPriority(a), degradedPriority(b)
		if pa != pb {
			return pa - pb
		}
		return strings.Compare(a, b)
	})
	return out
}

// DeriveHeaderIndicator computes the canonical global header indicator projection from HubStatus
// per Dev Plan §2.7 and Master Plan C2.
func DeriveHeaderIndicator(status *HubStatusState) HeaderIndicatorState {
	if status == nil || len(status.Degraded) == 0 {
		affects := []string{}
		if status != nil {
			affects = sortDegradedKinds(status.AffectsMe)
		}
		return HeaderIndicatorState{
			Visible:     false,
			PrimaryKind: "",
			ExtraCount:  0,
			AffectsMe:   affects,
		}
	}
	kinds := make([]string, 0, len(status.Degraded))
	for _, r := range status.Degraded {
		kinds = append(kinds, r.Kind)
	}
	sorted := sortDegradedKinds(kinds)
	if len(sorted) == 0 {
		return HeaderIndicatorState{
			Visible:     false,
			PrimaryKind: "",
			ExtraCount:  0,
			AffectsMe:   sortDegradedKinds(status.AffectsMe),
		}
	}
	return HeaderIndicatorState{
		Visible:     true,
		PrimaryKind: sorted[0],
		ExtraCount:  int32(len(sorted) - 1),
		AffectsMe:   sortDegradedKinds(status.AffectsMe),
	}
}

// ReduceHub is the pure reference reducer for the `hub` topic and connection-wide `HubStatus` frames.
func ReduceHub(prev HubState, frame *guildhallv1.ServerFrame) HubState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceHubSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceHubEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceHubEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicHub)
		return next
	case *guildhallv1.ServerFrame_HubStatus:
		next := prev.Clone()
		if f.HubStatus == nil {
			next.LastOutcome = OutcomeIgnored
			return next
		}
		next.Status = hubStatusFromProto(f.HubStatus)
		next.HeaderIndicator = DeriveHeaderIndicator(next.Status)
		if next.Status != nil && next.Status.OnDuty != nil {
			next.OnDuty = cloneOnDutyNow(next.Status.OnDuty)
		}
		next.LastOutcome = OutcomeHubStatus
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func reduceHubSnapshot(prev HubState, snap *guildhallv1.Snapshot) HubState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicHub) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	hs, ok := snap.GetState().(*guildhallv1.Snapshot_Hub)
	if !ok || hs.Hub == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := hs.Hub
	next := NewHubState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Status = hubStatusFromProto(data.GetStatus())
	next.HeaderIndicator = DeriveHeaderIndicator(next.Status)
	for _, a := range data.GetOpenAlerts() {
		next.OpenAlerts = append(next.OpenAlerts, alertFromProto(a))
	}
	next.OnDuty = onDutyNowFromProto(data.GetOnDuty())
	for _, n := range data.GetNodes() {
		next.Nodes = append(next.Nodes, buildNodeFromProto(n))
	}
	next.NodesCount = int32(len(next.Nodes))
	for _, tp := range data.GetPendingTwoPerson() {
		next.PendingTwoPerson = append(next.PendingTwoPerson, twoPersonFromProto(tp))
	}
	return next
}

func ensureHubStatus(s *HubState) *HubStatusState {
	if s.Status == nil {
		s.Status = &HubStatusState{
			Degraded:  []DegradedReasonState{},
			AffectsMe: []string{},
		}
	}
	return s.Status
}

func recomputeAlertCounts(alerts []AlertRecord) *AlertCountsState {
	c := &AlertCountsState{}
	for _, a := range alerts {
		if a.State == guildhallv1.AlertState_ALERT_STATE_RESOLVED.String() {
			continue
		}
		c.Open++
		switch a.Severity {
		case guildhallv1.AlertSeverity_ALERT_SEVERITY_CRITICAL.String():
			c.Critical++
		case guildhallv1.AlertSeverity_ALERT_SEVERITY_WARNING.String():
			c.Warning++
		case guildhallv1.AlertSeverity_ALERT_SEVERITY_INFO.String():
			c.Info++
		}
		if a.State == guildhallv1.AlertState_ALERT_STATE_OPEN.String() {
			c.Unacknowledged++
		}
	}
	return c
}

func applyAlertCounts(s *HubState, counts *guildhallv1.AlertCounts) {
	st := ensureHubStatus(s)
	if counts != nil {
		st.Alerts = alertCountsFromProto(counts)
	} else {
		st.Alerts = recomputeAlertCounts(s.OpenAlerts)
	}
}

func upsertAlert(list []AlertRecord, rec AlertRecord) []AlertRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func removeAlertByID(list []AlertRecord, id string) []AlertRecord {
	out := make([]AlertRecord, 0, len(list))
	for _, a := range list {
		if a.ID != id {
			out = append(out, a)
		}
	}
	return out
}

func upsertTwoPerson(list []TwoPersonRequestRecord, rec TwoPersonRequestRecord) []TwoPersonRequestRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func removeTwoPersonByID(list []TwoPersonRequestRecord, id string) []TwoPersonRequestRecord {
	out := make([]TwoPersonRequestRecord, 0, len(list))
	for _, tp := range list {
		if tp.ID != id {
			out = append(out, tp)
		}
	}
	return out
}

func isTwoPersonPendingState(state string) bool {
	return state == guildhallv1.TwoPersonState_TWO_PERSON_STATE_PENDING.String() ||
		state == guildhallv1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED.String()
}

func upsertHubMember(list []MemberRecord, rec MemberRecord) []MemberRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func upsertTestRecord(list []TestRecord, p *guildhallv1.TestPayload) []TestRecord {
	rec := TestRecord{
		TestID:    p.GetTestId(),
		Kind:      p.GetKind(),
		SubjectID: p.GetSubjectId(),
		Result:    testResultFromProto(p.GetResult()),
	}
	for i := range list {
		if list[i].TestID == rec.TestID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func applyHandoverEvent(s *HubState, p *guildhallv1.HandoverPayload, completed bool) {
	if p == nil {
		return
	}
	hid := p.GetHandoverId()
	idx := -1
	for i := range s.Handovers {
		if s.Handovers[i].HandoverID == hid {
			idx = i
			break
		}
	}
	if idx == -1 {
		s.Handovers = append(s.Handovers, HandoverRecord{
			HandoverID: hid,
			MemberID:   p.GetMemberId(),
			OpenItems:  p.GetOpenItems(),
			Completed:  completed,
			Items:      []HandoverItemRecord{},
		})
		idx = len(s.Handovers) - 1
	} else {
		if p.GetMemberId() != "" {
			s.Handovers[idx].MemberID = p.GetMemberId()
		}
		s.Handovers[idx].OpenItems = p.GetOpenItems()
		if completed {
			s.Handovers[idx].Completed = true
		}
	}
	if item := p.GetItem(); item != nil {
		rec := handoverItemFromProto(item)
		found := false
		for i := range s.Handovers[idx].Items {
			if s.Handovers[idx].Items[i].ID == rec.ID {
				s.Handovers[idx].Items[i] = rec
				found = true
				break
			}
		}
		if !found {
			s.Handovers[idx].Items = append(s.Handovers[idx].Items, rec)
		}
	}
}

func upsertDevAccount(list []DeveloperAccountRecord, rec DeveloperAccountRecord) []DeveloperAccountRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func upsertChecklist(list []ChecklistRunRecord, rec ChecklistRunRecord) []ChecklistRunRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func reduceHubEvent(prev HubState, ev *guildhallv1.Event) HubState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicHub) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_HubProfile:
		if p.HubProfile != nil && p.HubProfile.GetProfile() != nil {
			ensureHubStatus(&next).Profile = hubProfileFromProto(p.HubProfile.GetProfile())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_HubGuard:
		if p.HubGuard != nil {
			g := p.HubGuard.GetGuard()
			next.Guards[g] = HubGuardState{
				Guard:  g,
				Level:  p.HubGuard.GetLevel(),
				Detail: p.HubGuard.GetDetail(),
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_HubWindow:
		if p.HubWindow != nil {
			st := ensureHubStatus(&next)
			if p.HubWindow.GetWindow() != nil {
				st.Window = windowStatusFromProto(p.HubWindow.GetWindow())
			}
			if st.Window != nil {
				if p.HubWindow.GetManualBy() != "" {
					st.Window.ManualBy = p.HubWindow.GetManualBy()
				}
				if p.HubWindow.ManualAt != nil {
					st.Window.ManualAt = cloneInt64Ptr(p.HubWindow.ManualAt)
				}
			}
			next.HeaderIndicator = DeriveHeaderIndicator(next.Status)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_NodeState:
		if p.NodeState != nil && p.NodeState.GetNode() != nil {
			rec := buildNodeFromProto(p.NodeState.GetNode())
			found := false
			for i := range next.Nodes {
				if next.Nodes[i].ID == rec.ID {
					next.Nodes[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.Nodes = append(next.Nodes, rec)
			}
			next.NodesCount = int32(len(next.Nodes))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_NodesChanged:
		if p.NodesChanged != nil {
			next.NodesCount = p.NodesChanged.GetCount()
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ScheduleMissed:
		if p.ScheduleMissed != nil && p.ScheduleMissed.GetJob() != nil {
			j := p.ScheduleMissed.GetJob()
			rec := MissedJobRefState{
				Job:    j.GetJob(),
				DueAt:  j.GetDueAt(),
				Reason: j.GetReason(),
			}
			found := false
			for i := range next.MissedSchedules {
				if next.MissedSchedules[i].Job == rec.Job && next.MissedSchedules[i].DueAt == rec.DueAt {
					next.MissedSchedules[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.MissedSchedules = append(next.MissedSchedules, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertRaised:
		if p.AlertRaised != nil {
			if p.AlertRaised.GetAlert() != nil {
				next.OpenAlerts = upsertAlert(next.OpenAlerts, alertFromProto(p.AlertRaised.GetAlert()))
			}
			applyAlertCounts(&next, p.AlertRaised.GetOpenCounts())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertAcked:
		if p.AlertAcked != nil {
			if p.AlertAcked.GetAlert() != nil {
				next.OpenAlerts = upsertAlert(next.OpenAlerts, alertFromProto(p.AlertAcked.GetAlert()))
			}
			applyAlertCounts(&next, p.AlertAcked.GetOpenCounts())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertAssigned:
		if p.AlertAssigned != nil {
			if p.AlertAssigned.GetAlert() != nil {
				next.OpenAlerts = upsertAlert(next.OpenAlerts, alertFromProto(p.AlertAssigned.GetAlert()))
			}
			applyAlertCounts(&next, p.AlertAssigned.GetOpenCounts())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertResolved:
		if p.AlertResolved != nil {
			if p.AlertResolved.GetAlert() != nil {
				next.OpenAlerts = removeAlertByID(next.OpenAlerts, p.AlertResolved.GetAlert().GetId())
			}
			applyAlertCounts(&next, p.AlertResolved.GetOpenCounts())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AlertCleared:
		if p.AlertCleared != nil {
			if p.AlertCleared.GetAlert() != nil {
				next.OpenAlerts = removeAlertByID(next.OpenAlerts, p.AlertCleared.GetAlert().GetId())
			}
			applyAlertCounts(&next, p.AlertCleared.GetOpenCounts())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_OndutyChanged:
		if p.OndutyChanged != nil {
			od := onDutyNowFromProto(p.OndutyChanged.GetOnDuty())
			next.OnDuty = od
			ensureHubStatus(&next).OnDuty = cloneOnDutyNow(od)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MemberProvisioned:
		if p.MemberProvisioned != nil && p.MemberProvisioned.GetMember() != nil {
			next.Members = upsertHubMember(next.Members, *memberFromProto(p.MemberProvisioned.GetMember()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MemberActivated:
		if p.MemberActivated != nil && p.MemberActivated.GetMember() != nil {
			next.Members = upsertHubMember(next.Members, *memberFromProto(p.MemberActivated.GetMember()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MemberDeactivated:
		if p.MemberDeactivated != nil && p.MemberDeactivated.GetMember() != nil {
			next.Members = upsertHubMember(next.Members, *memberFromProto(p.MemberDeactivated.GetMember()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MemberReactivated:
		if p.MemberReactivated != nil && p.MemberReactivated.GetMember() != nil {
			next.Members = upsertHubMember(next.Members, *memberFromProto(p.MemberReactivated.GetMember()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MemberUpdated:
		if p.MemberUpdated != nil && p.MemberUpdated.GetMember() != nil {
			next.Members = upsertHubMember(next.Members, *memberFromProto(p.MemberUpdated.GetMember()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_RoleGranted:
		if p.RoleGranted != nil && p.RoleGranted.GetGrant() != nil {
			grant := roleGrantFromProto(p.RoleGranted.GetGrant())
			key := roleGrantKey(grant)
			found := false
			for i := range next.Roles {
				if roleGrantKey(next.Roles[i]) == key {
					next.Roles[i] = grant
					found = true
					break
				}
			}
			if !found {
				next.Roles = append(next.Roles, grant)
			}
			for i := range next.Members {
				if next.Members[i].ID == grant.MemberID {
					mFound := false
					for j := range next.Members[i].Roles {
						if roleGrantKey(next.Members[i].Roles[j]) == key {
							next.Members[i].Roles[j] = cloneRoleGrant(grant)
							mFound = true
							break
						}
					}
					if !mFound {
						next.Members[i].Roles = append(next.Members[i].Roles, cloneRoleGrant(grant))
					}
				}
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_RoleRevoked:
		if p.RoleRevoked != nil && p.RoleRevoked.GetGrant() != nil {
			grant := roleGrantFromProto(p.RoleRevoked.GetGrant())
			key := roleGrantKey(grant)
			rem := make([]RoleGrantRecord, 0, len(next.Roles))
			for _, g := range next.Roles {
				if roleGrantKey(g) != key {
					rem = append(rem, g)
				}
			}
			next.Roles = rem
			for i := range next.Members {
				if next.Members[i].ID == grant.MemberID {
					mRem := make([]RoleGrantRecord, 0, len(next.Members[i].Roles))
					for _, g := range next.Members[i].Roles {
						if roleGrantKey(g) != key {
							mRem = append(mRem, g)
						}
					}
					next.Members[i].Roles = mRem
				}
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_OwnershipTransferStarted:
		if p.OwnershipTransferStarted != nil {
			next.OwnershipTransfer = ownershipTransferFromProto(p.OwnershipTransferStarted.GetTransfer())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_OwnershipTransferred:
		if p.OwnershipTransferred != nil {
			tr := ownershipTransferFromProto(p.OwnershipTransferred.GetTransfer())
			next.OwnershipTransfer = tr
			if tr != nil {
				for i := range next.Members {
					if tr.To != nil && next.Members[i].ID == tr.To.MemberID {
						next.Members[i].IsOwner = true
					} else if tr.From != nil && next.Members[i].ID == tr.From.MemberID {
						next.Members[i].IsOwner = false
					}
				}
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_HandoverStarted:
		applyHandoverEvent(&next, p.HandoverStarted, false)
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_HandoverItemResolved:
		applyHandoverEvent(&next, p.HandoverItemResolved, false)
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_HandoverCompleted:
		applyHandoverEvent(&next, p.HandoverCompleted, true)
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TwopersonRequested:
		if p.TwopersonRequested != nil && p.TwopersonRequested.GetRequest() != nil {
			next.PendingTwoPerson = upsertTwoPerson(next.PendingTwoPerson, twoPersonFromProto(p.TwopersonRequested.GetRequest()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TwopersonConfirmed:
		if p.TwopersonConfirmed != nil && p.TwopersonConfirmed.GetRequest() != nil {
			rec := twoPersonFromProto(p.TwopersonConfirmed.GetRequest())
			if isTwoPersonPendingState(rec.State) {
				next.PendingTwoPerson = upsertTwoPerson(next.PendingTwoPerson, rec)
			} else {
				next.PendingTwoPerson = removeTwoPersonByID(next.PendingTwoPerson, rec.ID)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TwopersonCancelled:
		if p.TwopersonCancelled != nil && p.TwopersonCancelled.GetRequest() != nil {
			next.PendingTwoPerson = removeTwoPersonByID(next.PendingTwoPerson, p.TwopersonCancelled.GetRequest().GetId())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TwopersonExpired:
		if p.TwopersonExpired != nil && p.TwopersonExpired.GetRequest() != nil {
			next.PendingTwoPerson = removeTwoPersonByID(next.PendingTwoPerson, p.TwopersonExpired.GetRequest().GetId())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_WindowChanged:
		if p.WindowChanged != nil {
			wc := &WindowChangedRecord{
				Version:      p.WindowChanged.GetVersion(),
				By:           p.WindowChanged.GetBy(),
				DerivedTimes: cloneStringMap(p.WindowChanged.GetDerivedTimes()),
			}
			if s := p.WindowChanged.GetSetting(); s != nil {
				wc.Setting = &ExclusiveWindowSettingState{
					Enabled: s.GetEnabled(),
					Start:   s.GetStart(),
					End:     s.GetEnd(),
					Days:    cloneStrings(s.GetDays()),
					TZ:      s.GetTz(),
				}
				if next.Status != nil && next.Status.Window != nil {
					next.Status.Window.Enabled = s.GetEnabled()
					next.Status.Window.Start = s.GetStart()
					next.Status.Window.End = s.GetEnd()
					next.Status.Window.Days = cloneStrings(s.GetDays())
					next.Status.Window.ConfigVersion = p.WindowChanged.GetVersion()
				}
			}
			next.WindowSetting = wc
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_StorageStatus:
		if p.StorageStatus != nil {
			targets := make([]BackupTargetRecord, 0, len(p.StorageStatus.GetTargets()))
			for _, t := range p.StorageStatus.GetTargets() {
				targets = append(targets, backupTargetFromProto(t))
			}
			next.Storage = &StorageStatusRecord{
				ArchiveStatus: p.StorageStatus.GetArchiveStatus().String(),
				LastPushAt:    cloneInt64Ptr(p.StorageStatus.LastPushAt),
				LagSeconds:    cloneInt64Ptr(p.StorageStatus.LagSeconds),
				Targets:       targets,
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TestProgress:
		if p.TestProgress != nil {
			next.Tests = upsertTestRecord(next.Tests, p.TestProgress)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TestCompleted:
		if p.TestCompleted != nil {
			next.Tests = upsertTestRecord(next.Tests, p.TestCompleted)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_CloudrunnerChanged:
		if p.CloudrunnerChanged != nil && p.CloudrunnerChanged.GetRunner() != nil {
			rec := cloudRunnerFromProto(p.CloudrunnerChanged.GetRunner())
			found := false
			for i := range next.CloudRunners {
				if next.CloudRunners[i].ID == rec.ID {
					next.CloudRunners[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.CloudRunners = append(next.CloudRunners, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SettingChanged:
		if p.SettingChanged != nil {
			rec := SettingChangedRecord{
				Key:     p.SettingChanged.GetKey(),
				Scope:   p.SettingChanged.GetScope().String(),
				OldJSON: p.SettingChanged.GetOldJson(),
				NewJSON: p.SettingChanged.GetNewJson(),
				Version: p.SettingChanged.GetVersion(),
				By:      p.SettingChanged.GetBy(),
			}
			found := false
			for i := range next.Settings {
				if next.Settings[i].Key == rec.Key && next.Settings[i].Scope == rec.Scope {
					next.Settings[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.Settings = append(next.Settings, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ClientErrorsChanged:
		if p.ClientErrorsChanged != nil {
			next.ClientErrorsCount = p.ClientErrorsChanged.GetCount()
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_PrivacyAcked:
		if p.PrivacyAcked != nil {
			rec := PrivacyAckRecord{
				MemberID: p.PrivacyAcked.GetMemberId(),
				Version:  p.PrivacyAcked.GetVersion(),
				Client:   p.PrivacyAcked.GetClient(),
				DeviceID: p.PrivacyAcked.GetDeviceId(),
			}
			found := false
			for i := range next.RecentPrivacyAcks {
				if next.RecentPrivacyAcks[i].MemberID == rec.MemberID {
					next.RecentPrivacyAcks[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.RecentPrivacyAcks = append(next.RecentPrivacyAcks, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SigningWindowsProviderChanged:
		if p.SigningWindowsProviderChanged != nil && p.SigningWindowsProviderChanged.GetProvider() != nil {
			next.WindowsSigningProvider = windowsSigningProviderFromProto(p.SigningWindowsProviderChanged.GetProvider())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SigningWindowsTest:
		if p.SigningWindowsTest != nil {
			next.Tests = upsertTestRecord(next.Tests, p.SigningWindowsTest)
			if next.WindowsSigningProvider != nil && p.SigningWindowsTest.GetResult() != nil {
				next.WindowsSigningProvider.LastTest = testResultFromProto(p.SigningWindowsTest.GetResult())
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DeveloperAccountSaved:
		if p.DeveloperAccountSaved != nil && p.DeveloperAccountSaved.GetAccount() != nil {
			next.DeveloperAccounts = upsertDevAccount(next.DeveloperAccounts, developerAccountFromProto(p.DeveloperAccountSaved.GetAccount()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DeveloperAccountChecked:
		if p.DeveloperAccountChecked != nil && p.DeveloperAccountChecked.GetAccount() != nil {
			next.DeveloperAccounts = upsertDevAccount(next.DeveloperAccounts, developerAccountFromProto(p.DeveloperAccountChecked.GetAccount()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DeveloperAccountConfirmed:
		if p.DeveloperAccountConfirmed != nil && p.DeveloperAccountConfirmed.GetAccount() != nil {
			next.DeveloperAccounts = upsertDevAccount(next.DeveloperAccounts, developerAccountFromProto(p.DeveloperAccountConfirmed.GetAccount()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DevinfoRemoteSaved:
		if p.DevinfoRemoteSaved != nil && p.DevinfoRemoteSaved.GetRemote() != nil {
			next.DevinfoRemote = devinfoRemoteFromProto(p.DevinfoRemoteSaved.GetRemote())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DevinfoRemoteTested:
		if p.DevinfoRemoteTested != nil {
			next.Tests = upsertTestRecord(next.Tests, p.DevinfoRemoteTested)
			if next.DevinfoRemote != nil && p.DevinfoRemoteTested.GetResult() != nil {
				next.DevinfoRemote.LastTest = testResultFromProto(p.DevinfoRemoteTested.GetResult())
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DevinfoDriftReported:
		if p.DevinfoDriftReported != nil && p.DevinfoDriftReported.GetRemote() != nil {
			next.DevinfoRemote = devinfoRemoteFromProto(p.DevinfoDriftReported.GetRemote())
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ChecklistStarted:
		if p.ChecklistStarted != nil && p.ChecklistStarted.GetRun() != nil {
			next.Checklists = upsertChecklist(next.Checklists, checklistRunFromProto(p.ChecklistStarted.GetRun()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ChecklistStepUpdated:
		if p.ChecklistStepUpdated != nil && p.ChecklistStepUpdated.GetRun() != nil {
			next.Checklists = upsertChecklist(next.Checklists, checklistRunFromProto(p.ChecklistStepUpdated.GetRun()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ChecklistCompleted:
		if p.ChecklistCompleted != nil && p.ChecklistCompleted.GetRun() != nil {
			next.Checklists = upsertChecklist(next.Checklists, checklistRunFromProto(p.ChecklistCompleted.GetRun()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ChecklistCancelled:
		if p.ChecklistCancelled != nil && p.ChecklistCancelled.GetRun() != nil {
			next.Checklists = upsertChecklist(next.Checklists, checklistRunFromProto(p.ChecklistCancelled.GetRun()))
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}

// ---------- Hub conversion & cloning helpers ----------

func hubProfileFromProto(p *guildhallv1.HubProfile) *HubProfileState {
	if p == nil {
		return nil
	}
	return &HubProfileState{
		Name:          p.GetName().String(),
		MemoryBytes:   p.GetMemoryBytes(),
		DiskClass:     p.GetDiskClass(),
		Forced:        p.GetForced(),
		RestartNeeded: p.GetRestartNeeded(),
		DisplayName:   p.GetDisplayName(),
		DisplayKey:    p.GetDisplayKey(),
		Detected:      p.GetDetected().String(),
	}
}

func windowStatusFromProto(w *guildhallv1.WindowStatus) *WindowStatusState {
	if w == nil {
		return nil
	}
	return &WindowStatusState{
		Enabled:          w.GetEnabled(),
		Effective:        w.GetEffective(),
		Active:           w.GetActive(),
		Manual:           w.GetManual(),
		ManualBy:         w.GetManualBy(),
		ManualAt:         cloneInt64Ptr(w.ManualAt),
		Start:            w.GetStart(),
		End:              w.GetEnd(),
		Days:             cloneStrings(w.GetDays()),
		NextStartAt:      cloneInt64Ptr(w.NextStartAt),
		NextEndAt:        cloneInt64Ptr(w.NextEndAt),
		State:            w.GetState().String(),
		HeavyJobsWaiting: w.GetHeavyJobsWaiting(),
		ConfigVersion:    w.GetConfigVersion(),
	}
}

func alertCountsFromProto(c *guildhallv1.AlertCounts) *AlertCountsState {
	if c == nil {
		return nil
	}
	return &AlertCountsState{
		Open:           c.GetOpen(),
		Critical:       c.GetCritical(),
		Warning:        c.GetWarning(),
		Info:           c.GetInfo(),
		Unacknowledged: c.GetUnacknowledged(),
	}
}

func onDutyNowFromProto(o *guildhallv1.OnDutyNow) *OnDutyNowState {
	if o == nil {
		return nil
	}
	out := &OnDutyNowState{
		RosterConfigured: o.GetRosterConfigured(),
	}
	if p := o.GetPrimary(); p != nil {
		out.Primary = &OnDutyPersonState{
			MemberID: p.GetMemberId(),
			Name:     p.GetName(),
			Until:    p.GetUntil(),
		}
	}
	if b := o.GetBackup(); b != nil {
		out.Backup = &OnDutyPersonState{
			MemberID: b.GetMemberId(),
			Name:     b.GetName(),
			Until:    b.GetUntil(),
		}
	}
	return out
}

func hubStatusFromProto(hs *guildhallv1.HubStatus) *HubStatusState {
	if hs == nil {
		return nil
	}
	degraded := make([]DegradedReasonState, 0, len(hs.GetDegraded()))
	for _, d := range hs.GetDegraded() {
		degraded = append(degraded, DegradedReasonState{
			Kind:              d.GetKind().String(),
			Since:             d.GetSince(),
			ExpectedUntil:     cloneInt64Ptr(d.ExpectedUntil),
			ExpectedDurationS: cloneInt64Ptr(d.ExpectedDurationS),
			Params:            cloneStringMap(d.GetParams()),
		})
	}
	affects := make([]string, 0, len(hs.GetAffectsMe()))
	for _, a := range hs.GetAffectsMe() {
		affects = append(affects, a.String())
	}
	out := &HubStatusState{
		SentAt:     hs.GetSentAt(),
		Degraded:   degraded,
		AffectsMe:  affects,
		Profile:    hubProfileFromProto(hs.GetProfile()),
		Window:     windowStatusFromProto(hs.GetWindow()),
		Recovering: hs.GetRecovering(),
		Alerts:     alertCountsFromProto(hs.GetAlerts()),
		OnDuty:     onDutyNowFromProto(hs.GetOnDuty()),
	}
	if m := hs.GetMemory(); m != nil {
		out.Memory = &MemoryStatusState{
			Pressure:             m.GetPressure().String(),
			UsedBytes:            m.GetUsedBytes(),
			TotalBytes:           m.GetTotalBytes(),
			SwapBytes:            m.GetSwapBytes(),
			CompressedBytes:      m.GetCompressedBytes(),
			SwapWritesTodayBytes: m.GetSwapWritesTodayBytes(),
		}
	}
	if d := hs.GetDisk(); d != nil {
		out.Disk = &DiskStatusState{
			UsedPercent: d.GetUsedPercent(),
			Level:       d.GetLevel(),
			FreeBytes:   d.GetFreeBytes(),
		}
	}
	if q := hs.GetQueue(); q != nil {
		out.Queue = &HubQueueStatusState{
			Paused:       q.GetPaused(),
			PausedBy:     q.GetPausedBy(),
			PausedAt:     cloneInt64Ptr(q.PausedAt),
			Length:       q.GetLength(),
			RunningJobID: q.GetRunningJobId(),
			RunningRoute: q.GetRunningRoute(),
		}
	}
	if u := hs.GetUps(); u != nil {
		out.Ups = &UpsStatusState{
			Present:     u.GetPresent(),
			OnBattery:   u.GetOnBattery(),
			Percent:     u.GetPercent(),
			MinutesLeft: u.GetMinutesLeft(),
			State:       u.GetState().String(),
		}
	}
	if k := hs.GetKillSwitch(); k != nil {
		out.KillSwitch = &KillSwitchStatusState{
			On:                 k.GetOn(),
			Scope:              k.GetScope(),
			IncludeBuildIntake: k.GetIncludeBuildIntake(),
		}
	}
	return out
}

func cloneHubStatus(hs *HubStatusState) *HubStatusState {
	if hs == nil {
		return nil
	}
	cp := *hs
	cp.Degraded = make([]DegradedReasonState, 0, len(hs.Degraded))
	for _, d := range hs.Degraded {
		d.ExpectedUntil = cloneInt64Ptr(d.ExpectedUntil)
		d.ExpectedDurationS = cloneInt64Ptr(d.ExpectedDurationS)
		d.Params = cloneStringMap(d.Params)
		cp.Degraded = append(cp.Degraded, d)
	}
	cp.AffectsMe = cloneStrings(hs.AffectsMe)
	if hs.Memory != nil {
		m := *hs.Memory
		cp.Memory = &m
	}
	if hs.Disk != nil {
		d := *hs.Disk
		cp.Disk = &d
	}
	if hs.Queue != nil {
		q := *hs.Queue
		q.PausedAt = cloneInt64Ptr(q.PausedAt)
		cp.Queue = &q
	}
	if hs.Profile != nil {
		p := *hs.Profile
		cp.Profile = &p
	}
	if hs.Window != nil {
		w := *hs.Window
		w.ManualAt = cloneInt64Ptr(w.ManualAt)
		w.Days = cloneStrings(w.Days)
		w.NextStartAt = cloneInt64Ptr(w.NextStartAt)
		w.NextEndAt = cloneInt64Ptr(w.NextEndAt)
		cp.Window = &w
	}
	if hs.Ups != nil {
		u := *hs.Ups
		cp.Ups = &u
	}
	if hs.KillSwitch != nil {
		k := *hs.KillSwitch
		cp.KillSwitch = &k
	}
	if hs.Alerts != nil {
		a := *hs.Alerts
		cp.Alerts = &a
	}
	cp.OnDuty = cloneOnDutyNow(hs.OnDuty)
	return &cp
}

func cloneHeaderIndicator(hi HeaderIndicatorState) HeaderIndicatorState {
	hi.AffectsMe = cloneStrings(hi.AffectsMe)
	return hi
}

func cloneOnDutyNow(o *OnDutyNowState) *OnDutyNowState {
	if o == nil {
		return nil
	}
	cp := &OnDutyNowState{RosterConfigured: o.RosterConfigured}
	if o.Primary != nil {
		p := *o.Primary
		cp.Primary = &p
	}
	if o.Backup != nil {
		b := *o.Backup
		cp.Backup = &b
	}
	return cp
}

func alertFromProto(a *guildhallv1.Alert) AlertRecord {
	if a == nil {
		return AlertRecord{Params: map[string]string{}}
	}
	return AlertRecord{
		ID:              a.GetId(),
		Kind:            a.GetKind(),
		Severity:        a.GetSeverity().String(),
		State:           a.GetState().String(),
		Source:          a.GetSource(),
		SubjectRef:      a.GetSubjectRef(),
		TitleKey:        a.GetTitleKey(),
		Params:          cloneStringMap(a.GetParams()),
		CreatedAt:       a.GetCreatedAt(),
		LastSeenAt:      a.GetLastSeenAt(),
		Count:           a.GetCount(),
		RoutedTo:        memberRefFromProto(a.GetRoutedTo()),
		EscalationLevel: a.GetEscalationLevel(),
		AssignedTo:      memberRefFromProto(a.GetAssignedTo()),
		AckedBy:         memberRefFromProto(a.GetAckedBy()),
		AckedAt:         cloneInt64Ptr(a.AckedAt),
		ResolvedBy:      memberRefFromProto(a.GetResolvedBy()),
		ResolvedAt:      cloneInt64Ptr(a.ResolvedAt),
		Note:            a.GetNote(),
		DedupeKey:       a.GetDedupeKey(),
	}
}

func cloneAlerts(list []AlertRecord) []AlertRecord {
	out := make([]AlertRecord, 0, len(list))
	for _, a := range list {
		a.Params = cloneStringMap(a.Params)
		a.RoutedTo = cloneMemberRef(a.RoutedTo)
		a.AssignedTo = cloneMemberRef(a.AssignedTo)
		a.AckedBy = cloneMemberRef(a.AckedBy)
		a.AckedAt = cloneInt64Ptr(a.AckedAt)
		a.ResolvedBy = cloneMemberRef(a.ResolvedBy)
		a.ResolvedAt = cloneInt64Ptr(a.ResolvedAt)
		out = append(out, a)
	}
	return out
}

func buildNodeFromProto(n *guildhallv1.BuildNode) BuildNodeRecord {
	if n == nil {
		return BuildNodeRecord{
			Capabilities: []string{},
			Labels:       []string{},
			PinnedKinds:  []string{},
			Checks:       []NodeCheckState{},
			Health:       []string{},
		}
	}
	pinned := make([]string, 0, len(n.GetPinnedKinds()))
	for _, k := range n.GetPinnedKinds() {
		pinned = append(pinned, k.String())
	}
	checks := make([]NodeCheckState, 0, len(n.GetChecks()))
	for _, c := range n.GetChecks() {
		checks = append(checks, NodeCheckState{
			Key:       c.GetKey(),
			State:     c.GetState().String(),
			DetailKey: c.GetDetailKey(),
			Args:      cloneStringMap(c.GetArgs()),
			At:        c.GetAt(),
		})
	}
	var res *NodeResourcesState
	if r := n.GetResources(); r != nil {
		res = &NodeResourcesState{
			CPUCores:       r.GetCpuCores(),
			MemBytes:       r.GetMemBytes(),
			DiskFreeBytes:  r.GetDiskFreeBytes(),
			DiskTotalBytes: r.GetDiskTotalBytes(),
			Load1:          r.GetLoad1(),
			NodeTimeMs:     r.GetNodeTimeMs(),
		}
	}
	return BuildNodeRecord{
		ID:             n.GetId(),
		Name:           n.GetName(),
		OS:             n.GetOs().String(),
		Arch:           n.GetArch(),
		Owner:          memberRefFromProto(n.GetOwner()),
		State:          n.GetState().String(),
		Capabilities:   cloneStrings(n.GetCapabilities()),
		Labels:         cloneStrings(n.GetLabels()),
		PinnedKinds:    pinned,
		TrustedSigning: n.GetTrustedSigning(),
		Overflow:       n.GetOverflow(),
		Enabled:        n.GetEnabled(),
		Resources:      res,
		LastSeenAt:     cloneInt64Ptr(n.LastSeenAt),
		Version:        n.GetVersion(),
		CertNotAfter:   cloneInt64Ptr(n.CertNotAfter),
		RunningJobID:   n.GetRunningJobId(),
		Checks:         checks,
		SetupStep:      cloneInt32Ptr(n.SetupStep),
		ClockSkewMs:    cloneInt64Ptr(n.ClockSkewMs),
		Health:         cloneStrings(n.GetHealth()),
		RegisteredBy:   n.GetRegisteredBy(),
		CreatedAt:      n.GetCreatedAt(),
		VersionRow:     n.GetVersionRow(),
	}
}

func cloneBuildNodes(list []BuildNodeRecord) []BuildNodeRecord {
	out := make([]BuildNodeRecord, 0, len(list))
	for _, n := range list {
		n.Owner = cloneMemberRef(n.Owner)
		n.Capabilities = cloneStrings(n.Capabilities)
		n.Labels = cloneStrings(n.Labels)
		n.PinnedKinds = cloneStrings(n.PinnedKinds)
		if n.Resources != nil {
			r := *n.Resources
			n.Resources = &r
		}
		n.LastSeenAt = cloneInt64Ptr(n.LastSeenAt)
		n.CertNotAfter = cloneInt64Ptr(n.CertNotAfter)
		checks := make([]NodeCheckState, 0, len(n.Checks))
		for _, c := range n.Checks {
			c.Args = cloneStringMap(c.Args)
			checks = append(checks, c)
		}
		n.Checks = checks
		n.SetupStep = cloneInt32Ptr(n.SetupStep)
		n.ClockSkewMs = cloneInt64Ptr(n.ClockSkewMs)
		n.Health = cloneStrings(n.Health)
		out = append(out, n)
	}
	return out
}

func twoPersonFromProto(tp *guildhallv1.TwoPersonRequest) TwoPersonRequestRecord {
	if tp == nil {
		return TwoPersonRequestRecord{}
	}
	return TwoPersonRequestRecord{
		ID:              tp.GetId(),
		Action:          tp.GetAction().String(),
		Target:          tp.GetTarget(),
		Summary:         tp.GetSummary(),
		Initiator:       memberRefFromProto(tp.GetInitiator()),
		InitiatedAt:     tp.GetInitiatedAt(),
		ExpiresAt:       tp.GetExpiresAt(),
		NeedsSuperAdmin: tp.GetNeedsSuperAdmin(),
		State:           tp.GetState().String(),
		Second:          memberRefFromProto(tp.GetSecond()),
		SecondAt:        cloneInt64Ptr(tp.SecondAt),
		SoloDueAt:       cloneInt64Ptr(tp.SoloDueAt),
		Result:          tp.GetResult(),
	}
}

func cloneTwoPersonRequests(list []TwoPersonRequestRecord) []TwoPersonRequestRecord {
	out := make([]TwoPersonRequestRecord, 0, len(list))
	for _, tp := range list {
		tp.Initiator = cloneMemberRef(tp.Initiator)
		tp.Second = cloneMemberRef(tp.Second)
		tp.SecondAt = cloneInt64Ptr(tp.SecondAt)
		tp.SoloDueAt = cloneInt64Ptr(tp.SoloDueAt)
		out = append(out, tp)
	}
	return out
}

func handoverItemFromProto(it *guildhallv1.HandoverItem) HandoverItemRecord {
	return HandoverItemRecord{
		ID:          it.GetId(),
		HandoverID:  it.GetHandoverId(),
		Kind:        it.GetKind().String(),
		Ref:         it.GetRef(),
		Summary:     it.GetSummary(),
		SuggestedTo: memberRefFromProto(it.GetSuggestedTo()),
		State:       it.GetState().String(),
		ResolvedTo:  memberRefFromProto(it.GetResolvedTo()),
		ResolvedBy:  it.GetResolvedBy(),
		ResolvedAt:  cloneInt64Ptr(it.ResolvedAt),
		Note:        it.GetNote(),
	}
}

func cloneHandovers(list []HandoverRecord) []HandoverRecord {
	out := make([]HandoverRecord, 0, len(list))
	for _, h := range list {
		items := make([]HandoverItemRecord, 0, len(h.Items))
		for _, it := range h.Items {
			it.SuggestedTo = cloneMemberRef(it.SuggestedTo)
			it.ResolvedTo = cloneMemberRef(it.ResolvedTo)
			it.ResolvedAt = cloneInt64Ptr(it.ResolvedAt)
			items = append(items, it)
		}
		h.Items = items
		out = append(out, h)
	}
	return out
}

func cloneWindowChanged(wc *WindowChangedRecord) *WindowChangedRecord {
	if wc == nil {
		return nil
	}
	cp := *wc
	cp.DerivedTimes = cloneStringMap(wc.DerivedTimes)
	if wc.Setting != nil {
		st := *wc.Setting
		st.Days = cloneStrings(st.Days)
		cp.Setting = &st
	}
	return &cp
}

func backupTargetFromProto(t *guildhallv1.BackupTarget) BackupTargetRecord {
	return BackupTargetRecord{
		ID:              t.GetId(),
		Name:            t.GetName(),
		Kind:            t.GetKind().String(),
		SecretSet:       t.GetSecretSet(),
		ExtraRecipients: cloneStrings(t.GetExtraRecipients()),
		Enabled:         t.GetEnabled(),
		LastTest:        testResultFromProto(t.GetLastTest()),
		LastBackupAt:    cloneInt64Ptr(t.LastBackupAt),
		LastRestoreTest: testResultFromProto(t.GetLastRestoreTest()),
		Version:         t.GetVersion(),
	}
}

func cloneStorageStatus(st *StorageStatusRecord) *StorageStatusRecord {
	if st == nil {
		return nil
	}
	cp := *st
	cp.LastPushAt = cloneInt64Ptr(st.LastPushAt)
	cp.LagSeconds = cloneInt64Ptr(st.LagSeconds)
	targets := make([]BackupTargetRecord, 0, len(st.Targets))
	for _, t := range st.Targets {
		t.ExtraRecipients = cloneStrings(t.ExtraRecipients)
		t.LastTest = cloneTestResult(t.LastTest)
		t.LastBackupAt = cloneInt64Ptr(t.LastBackupAt)
		t.LastRestoreTest = cloneTestResult(t.LastRestoreTest)
		targets = append(targets, t)
	}
	cp.Targets = targets
	return &cp
}

func cloneTests(list []TestRecord) []TestRecord {
	out := make([]TestRecord, 0, len(list))
	for _, tr := range list {
		tr.Result = cloneTestResult(tr.Result)
		out = append(out, tr)
	}
	return out
}

func cloudRunnerFromProto(r *guildhallv1.CloudRunner) CloudRunnerRecord {
	return CloudRunnerRecord{
		ID:                r.GetId(),
		Name:              r.GetName(),
		Provider:          r.GetProvider().String(),
		Repository:        r.GetRepository(),
		Labels:            cloneStrings(r.GetLabels()),
		SecretSet:         r.GetSecretSet(),
		CostPerMinuteNote: r.GetCostPerMinuteNote(),
		SpendCapMicro:     cloneInt64Ptr(r.SpendCapMicro),
		SpendMonthMicro:   r.GetSpendMonthMicro(),
		Enabled:           r.GetEnabled(),
		LastTest:          testResultFromProto(r.GetLastTest()),
		Version:           r.GetVersion(),
	}
}

func cloneCloudRunners(list []CloudRunnerRecord) []CloudRunnerRecord {
	out := make([]CloudRunnerRecord, 0, len(list))
	for _, r := range list {
		r.Labels = cloneStrings(r.Labels)
		r.SpendCapMicro = cloneInt64Ptr(r.SpendCapMicro)
		r.LastTest = cloneTestResult(r.LastTest)
		out = append(out, r)
	}
	return out
}

func windowsSigningProviderFromProto(p *guildhallv1.WindowsSigningProvider) *WindowsSigningProviderRecord {
	if p == nil {
		return nil
	}
	var cfg *WindowsSigningConfigState
	if c := p.GetConfig(); c != nil {
		cfg = &WindowsSigningConfigState{
			PfxDevinfoPath:    c.GetPfxDevinfoPath(),
			Thumbprint:        c.GetThumbprint(),
			TimestampURL:      c.GetTimestampUrl(),
			ExternalEndpoint:  c.GetExternalEndpoint(),
			ExternalSecretRef: c.GetExternalSecretRef(),
		}
	}
	return &WindowsSigningProviderRecord{
		Provider:         p.GetProvider().String(),
		LabelKey:         p.GetLabelKey(),
		PublisherSubject: p.GetPublisherSubject(),
		CertExpiresAt:    cloneInt64Ptr(p.CertExpiresAt),
		LastTest:         testResultFromProto(p.GetLastTest()),
		Config:           cfg,
		Version:          p.GetVersion(),
	}
}

func developerAccountFromProto(a *guildhallv1.DeveloperAccount) DeveloperAccountRecord {
	return DeveloperAccountRecord{
		ID:          a.GetId(),
		Platform:    a.GetPlatform().String(),
		AccountKey:  a.GetAccountKey(),
		Status:      a.GetStatus().String(),
		LastCheck:   testResultFromProto(a.GetLastCheck()),
		ConfirmedBy: memberRefFromProto(a.GetConfirmedBy()),
		ConfirmedAt: cloneInt64Ptr(a.ConfirmedAt),
		Version:     a.GetVersion(),
	}
}

func cloneDeveloperAccounts(list []DeveloperAccountRecord) []DeveloperAccountRecord {
	out := make([]DeveloperAccountRecord, 0, len(list))
	for _, a := range list {
		a.LastCheck = cloneTestResult(a.LastCheck)
		a.ConfirmedBy = cloneMemberRef(a.ConfirmedBy)
		a.ConfirmedAt = cloneInt64Ptr(a.ConfirmedAt)
		out = append(out, a)
	}
	return out
}

func devinfoRemoteFromProto(r *guildhallv1.DevinfoRemote) *DevinfoRemoteRecord {
	if r == nil {
		return nil
	}
	var tm *TeamMirrorState
	if m := r.GetTeamMirror(); m != nil {
		tm = &TeamMirrorState{
			Enabled: m.GetEnabled(),
			Org:     m.GetOrg(),
			Team:    m.GetTeam(),
		}
	}
	return &DevinfoRemoteRecord{
		URL:                r.GetUrl(),
		AuthKind:           r.GetAuthKind().String(),
		SecretSet:          r.GetSecretSet(),
		SSHPublicKey:       r.GetSshPublicKey(),
		HostKeyFingerprint: r.GetHostKeyFingerprint(),
		TeamMirror:         tm,
		DriftLines:         cloneStrings(r.GetDriftLines()),
		DriftReportedAt:    cloneInt64Ptr(r.DriftReportedAt),
		LastTest:           testResultFromProto(r.GetLastTest()),
		Version:            r.GetVersion(),
	}
}

func checklistRunFromProto(r *guildhallv1.ChecklistRun) ChecklistRunRecord {
	steps := make([]ChecklistStepRecord, 0, len(r.GetSteps()))
	for _, st := range r.GetSteps() {
		links := make([]ChecklistLinkState, 0, len(st.GetLinks()))
		for _, l := range st.GetLinks() {
			links = append(links, ChecklistLinkState{
				TitleKey: l.GetTitleKey(),
				URL:      l.GetUrl(),
			})
		}
		steps = append(steps, ChecklistStepRecord{
			RunID:          st.GetRunId(),
			Index:          st.GetIndex(),
			Key:            st.GetKey(),
			Status:         st.GetStatus().String(),
			DescriptionKey: st.GetDescriptionKey(),
			Links:          links,
			Command:        st.GetCommand(),
			Detail:         st.GetDetail(),
			AutoDetected:   st.GetAutoDetected(),
			Required:       st.GetRequired(),
			UpdatedAt:      cloneInt64Ptr(st.UpdatedAt),
		})
	}
	return ChecklistRunRecord{
		ID:        r.GetId(),
		Kind:      r.GetKind().String(),
		Subject:   r.GetSubject(),
		StartedBy: memberRefFromProto(r.GetStartedBy()),
		StartedAt: r.GetStartedAt(),
		Status:    r.GetStatus().String(),
		EndedAt:   cloneInt64Ptr(r.EndedAt),
		Steps:     steps,
	}
}

func cloneChecklists(list []ChecklistRunRecord) []ChecklistRunRecord {
	out := make([]ChecklistRunRecord, 0, len(list))
	for _, c := range list {
		c.StartedBy = cloneMemberRef(c.StartedBy)
		c.EndedAt = cloneInt64Ptr(c.EndedAt)
		steps := make([]ChecklistStepRecord, 0, len(c.Steps))
		for _, st := range c.Steps {
			st.Links = slices.Clone(st.Links)
			if st.Links == nil {
				st.Links = []ChecklistLinkState{}
			}
			st.UpdatedAt = cloneInt64Ptr(st.UpdatedAt)
			steps = append(steps, st)
		}
		c.Steps = steps
		out = append(out, c)
	}
	return out
}
