package reducers

import (
	"slices"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// ProjectState is the canonical reducer state for topic `project:<id>`.
type ProjectState struct {
	BaseState
	Project      *ProjectRecord        `json:"project"`
	Threads      []ThreadRecord        `json:"threads"`
	Backlog      []BacklogItemRecord   `json:"backlog"`
	DailyLog     []DailyLogEntryRecord `json:"daily_log"`
	MetadataOnly bool                  `json:"metadata_only"`
}

// ProtocolBase returns the embedded protocol state.
func (s ProjectState) ProtocolBase() BaseState { return s.BaseState }

// NewProjectState creates an empty initial ProjectState for the given concrete topic.
func NewProjectState(topic string) ProjectState {
	return ProjectState{
		BaseState: BaseState{Topic: topic},
		Threads:   []ThreadRecord{},
		Backlog:   []BacklogItemRecord{},
		DailyLog:  []DailyLogEntryRecord{},
	}
}

// Clone returns a deep copy of ProjectState.
func (s ProjectState) Clone() ProjectState {
	cp := ProjectState{
		BaseState:    s.BaseState,
		MetadataOnly: s.MetadataOnly,
		Threads:      make([]ThreadRecord, 0, len(s.Threads)),
		Backlog:      make([]BacklogItemRecord, 0, len(s.Backlog)),
		DailyLog:     slices.Clone(s.DailyLog),
	}
	if cp.DailyLog == nil {
		cp.DailyLog = []DailyLogEntryRecord{}
	}
	if s.Project != nil {
		p := *s.Project
		p.RepositoryIDs = cloneStrings(p.RepositoryIDs)
		cp.Project = &p
	}
	for _, t := range s.Threads {
		t.BudgetCapMicro = cloneInt64Ptr(t.BudgetCapMicro)
		cp.Threads = append(cp.Threads, t)
	}
	for _, b := range s.Backlog {
		b.Conflicts = slices.Clone(b.Conflicts)
		if b.Conflicts == nil {
			b.Conflicts = []SyncConflictState{}
		}
		if b.Card != nil {
			c := *b.Card
			b.Card = &c
		}
		cp.Backlog = append(cp.Backlog, b)
	}
	return cp
}

// ReduceProject is the pure reference reducer for `project:<id>` topics.
func ReduceProject(prev ProjectState, frame *guildhallv1.ServerFrame) ProjectState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceProjectSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceProjectEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceProjectEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicProject)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func projectFromProto(p *guildhallv1.Project) *ProjectRecord {
	if p == nil {
		return nil
	}
	return &ProjectRecord{
		ID:             p.GetId(),
		OrganizationID: p.GetOrganizationId(),
		Name:           p.GetName(),
		Stage:          p.GetStage(),
		DefaultBackend: p.GetDefaultBackend(),
		FeishuGroupID:  p.GetFeishuGroupId(),
		FeishuBaseApp:  p.GetFeishuBaseApp(),
		RepositoryIDs:  cloneStrings(p.GetRepositoryIds()),
		CreatedAt:      p.GetCreatedAt(),
		Version:        p.GetVersion(),
		DepartmentID:   p.GetDepartmentId(),
	}
}

func boardCardFromProto(c *guildhallv1.BoardCard) *BoardCardState {
	if c == nil {
		return nil
	}
	return &BoardCardState{
		BacklogItemID: c.GetBacklogItemId(),
		Column:        c.GetColumn(),
		SortKey:       c.GetSortKey(),
		Version:       c.GetVersion(),
	}
}

func backlogItemFromProto(b *guildhallv1.BacklogItem) BacklogItemRecord {
	if b == nil {
		return BacklogItemRecord{Conflicts: []SyncConflictState{}}
	}
	conflicts := make([]SyncConflictState, 0, len(b.GetConflicts()))
	for _, c := range b.GetConflicts() {
		conflicts = append(conflicts, SyncConflictState{
			Field:      c.GetField(),
			LocalJSON:  c.GetLocalJson(),
			RemoteJSON: c.GetRemoteJson(),
			BaseJSON:   c.GetBaseJson(),
		})
	}
	return BacklogItemRecord{
		ID:             b.GetId(),
		ProjectID:      b.GetProjectId(),
		Key:            b.GetKey(),
		Title:          b.GetTitle(),
		FieldsJSON:     b.GetFieldsJson(),
		Version:        b.GetVersion(),
		FeishuRecordID: b.GetFeishuRecordId(),
		SyncState:      b.GetSyncState().String(),
		Conflicts:      conflicts,
		UpdatedBy:      b.GetUpdatedBy(),
		UpdatedAt:      b.GetUpdatedAt(),
		Card:           boardCardFromProto(b.GetCard()),
	}
}

func dailyLogEntryFromProto(e *guildhallv1.DailyLogEntry) DailyLogEntryRecord {
	if e == nil {
		return DailyLogEntryRecord{}
	}
	return DailyLogEntryRecord{
		ID:        e.GetId(),
		ProjectID: e.GetProjectId(),
		Day:       e.GetDay(),
		Kind:      e.GetKind(),
		Ref:       e.GetRef(),
		Body:      e.GetBody(),
		At:        e.GetAt(),
	}
}

func reduceProjectSnapshot(prev ProjectState, snap *guildhallv1.Snapshot) ProjectState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicProject) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ps, ok := snap.GetState().(*guildhallv1.Snapshot_Project)
	if !ok || ps.Project == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := ps.Project
	next := NewProjectState(snap.GetTopic())
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Project = projectFromProto(data.GetProject())
	next.MetadataOnly = data.GetMetadataOnly()
	for _, t := range data.GetThreads() {
		if tr := threadFromProto(t); tr != nil {
			next.Threads = append(next.Threads, *tr)
		}
	}
	for _, b := range data.GetBacklog() {
		next.Backlog = append(next.Backlog, backlogItemFromProto(b))
	}
	for _, d := range data.GetDailyLog() {
		next.DailyLog = append(next.DailyLog, dailyLogEntryFromProto(d))
	}
	return next
}

func upsertProjectThread(list []ThreadRecord, rec ThreadRecord) []ThreadRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func reduceProjectEvent(prev ProjectState, ev *guildhallv1.Event) ProjectState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicProject) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_ThreadUpdated:
		if p.ThreadUpdated != nil && p.ThreadUpdated.GetThread() != nil {
			next.Threads = upsertProjectThread(next.Threads, *threadFromProto(p.ThreadUpdated.GetThread()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadRenamed:
		if p.ThreadRenamed != nil && p.ThreadRenamed.GetThread() != nil {
			next.Threads = upsertProjectThread(next.Threads, *threadFromProto(p.ThreadRenamed.GetThread()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadStatus:
		if p.ThreadStatus != nil && p.ThreadStatus.GetThread() != nil {
			next.Threads = upsertProjectThread(next.Threads, *threadFromProto(p.ThreadStatus.GetThread()))
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadMovedToProject:
		if p.ThreadMovedToProject != nil && p.ThreadMovedToProject.GetThread() != nil {
			t := *threadFromProto(p.ThreadMovedToProject.GetThread())
			if next.Project != nil && t.ProjectID != next.Project.ID {
				rem := make([]ThreadRecord, 0, len(next.Threads))
				for _, existing := range next.Threads {
					if existing.ID != t.ID {
						rem = append(rem, existing)
					}
				}
				next.Threads = rem
			} else {
				next.Threads = upsertProjectThread(next.Threads, t)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BacklogUpdated:
		if p.BacklogUpdated != nil && p.BacklogUpdated.GetItem() != nil {
			rec := backlogItemFromProto(p.BacklogUpdated.GetItem())
			found := false
			for i := range next.Backlog {
				if next.Backlog[i].ID == rec.ID {
					next.Backlog[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.Backlog = append(next.Backlog, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BoardCardMoved:
		if p.BoardCardMoved != nil && p.BoardCardMoved.GetCard() != nil {
			card := boardCardFromProto(p.BoardCardMoved.GetCard())
			for i := range next.Backlog {
				if next.Backlog[i].ID == card.BacklogItemID {
					next.Backlog[i].Card = card
					break
				}
			}
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DailylogAdded:
		if p.DailylogAdded != nil && p.DailylogAdded.GetEntry() != nil {
			rec := dailyLogEntryFromProto(p.DailylogAdded.GetEntry())
			found := false
			for i := range next.DailyLog {
				if next.DailyLog[i].ID == rec.ID {
					next.DailyLog[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.DailyLog = append(next.DailyLog, rec)
			}
		}
		next.LastOutcome = OutcomeApplied

	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
