package reducers

import (
	"slices"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// WallState is the canonical reducer state for topic `wall`.
// Per R51 and Dev Plan §0.2 item 27: `WALL_MODE_FULL` is the default mode; `summary` and `ambient`
// never retain recent thread text or build log tails; private threads never appear in any mode.
type WallState struct {
	BaseState
	Mode        string             `json:"mode"`
	Scope       string             `json:"scope"`
	Threads     []WallThreadState  `json:"threads"`
	Queue       *WallQueueState    `json:"queue"`
	Projects    []WallProjectState `json:"projects"`
	GeneratedAt int64              `json:"generated_at"`
	Language    string             `json:"language"`
}

// ProtocolBase returns the embedded protocol state.
func (s WallState) ProtocolBase() BaseState { return s.BaseState }

// NewWallState creates an empty initial WallState for topic `wall`.
func NewWallState() WallState {
	return WallState{
		BaseState: BaseState{Topic: "wall"},
		Threads:   []WallThreadState{},
		Projects:  []WallProjectState{},
	}
}

// Clone returns a deep copy of WallState.
func (s WallState) Clone() WallState {
	cp := WallState{
		BaseState:   s.BaseState,
		Mode:        s.Mode,
		Scope:       s.Scope,
		Threads:     make([]WallThreadState, 0, len(s.Threads)),
		Projects:    slices.Clone(s.Projects),
		GeneratedAt: s.GeneratedAt,
		Language:    s.Language,
	}
	if cp.Projects == nil {
		cp.Projects = []WallProjectState{}
	}
	for _, t := range s.Threads {
		t.ActiveMemberNames = cloneStrings(t.ActiveMemberNames)
		t.Recent = slices.Clone(t.Recent)
		if t.Recent == nil {
			t.Recent = []WallLineState{}
		}
		cp.Threads = append(cp.Threads, t)
	}
	if s.Queue != nil {
		q := *s.Queue
		q.LogTail = cloneStrings(q.LogTail)
		q.RunNowAt = cloneInt64Ptr(q.RunNowAt)
		cp.Queue = &q
	}
	return cp
}

// ReduceWall is the pure reference reducer for the `wall` topic.
func ReduceWall(prev WallState, frame *guildhallv1.ServerFrame) WallState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceWallSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceWallEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceWallEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicWall)
		return next
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func applyWallPayload(s *WallState, data *guildhallv1.WallSnapshot) {
	if data == nil {
		return
	}
	mode := data.GetMode()
	if mode == guildhallv1.WallMode_WALL_MODE_UNSPECIFIED {
		// R51: `full` is the default mode for every wall.
		mode = guildhallv1.WallMode_WALL_MODE_FULL
	}
	isFull := mode == guildhallv1.WallMode_WALL_MODE_FULL
	isAmbient := mode == guildhallv1.WallMode_WALL_MODE_AMBIENT

	s.Mode = mode.String()
	s.Scope = data.GetScope()
	s.GeneratedAt = data.GetGeneratedAt()
	s.Language = data.GetLanguage()

	threads := make([]WallThreadState, 0, len(data.GetThreads()))
	for _, t := range data.GetThreads() {
		recent := []WallLineState{}
		if isFull {
			for _, l := range t.GetRecent() {
				recent = append(recent, WallLineState{
					SenderName: l.GetSenderName(),
					Text:       l.GetText(),
					At:         l.GetAt(),
					IsAgent:    l.GetIsAgent(),
				})
			}
		}
		title := t.GetTitle()
		if isAmbient {
			title = ""
		}
		threads = append(threads, WallThreadState{
			ThreadID:          t.GetThreadId(),
			ProjectID:         t.GetProjectId(),
			Title:             title,
			Status:            t.GetStatus(),
			ActiveMemberNames: cloneStrings(t.GetActiveMemberNames()),
			Recent:            recent,
			UpdatedAt:         t.GetUpdatedAt(),
		})
	}
	s.Threads = threads

	if q := data.GetQueue(); q != nil {
		logTail := []string{}
		if isFull {
			logTail = cloneStrings(q.GetLogTail())
		}
		s.Queue = &WallQueueState{
			Length:            q.GetLength(),
			RunningJobID:      q.GetRunningJobId(),
			RunningTitle:      q.GetRunningTitle(),
			RunningRouteLabel: q.GetRunningRouteLabel(),
			LogTail:           logTail,
			HeavyWindowStart:  q.GetHeavyWindowStart(),
			HeavyWindowEnd:    q.GetHeavyWindowEnd(),
			HeavyWindowActive: q.GetHeavyWindowActive(),
			RunNowByName:      q.GetRunNowByName(),
			RunNowAt:          cloneInt64Ptr(q.RunNowAt),
		}
	} else {
		s.Queue = nil
	}

	projects := make([]WallProjectState, 0, len(data.GetProjects()))
	for _, p := range data.GetProjects() {
		projects = append(projects, WallProjectState{
			ProjectID:    p.GetProjectId(),
			Name:         p.GetName(),
			Stage:        p.GetStage(),
			OpenThreads:  p.GetOpenThreads(),
			RunningTurns: p.GetRunningTurns(),
		})
	}
	s.Projects = projects
}

func reduceWallSnapshot(prev WallState, snap *guildhallv1.Snapshot) WallState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicWall) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ws, ok := snap.GetState().(*guildhallv1.Snapshot_Wall)
	if !ok || ws.Wall == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	next := NewWallState()
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	applyWallPayload(&next, ws.Wall)
	return next
}

func reduceWallEvent(prev WallState, ev *guildhallv1.Event) WallState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicWall) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_WallUpdated:
		applyWallPayload(&next, p.WallUpdated)
		next.LastOutcome = OutcomeApplied
	default:
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}
