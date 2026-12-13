package reducers

import (
	"encoding/base64"
	"slices"
	"strings"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// ThreadState is the canonical reducer state for topic `thread:<id>`.
type ThreadState struct {
	BaseState
	Thread          *ThreadRecord          `json:"thread"`
	Messages        []MessageRecord        `json:"messages"`
	RunningTurn     *TurnRecord            `json:"running_turn"`
	LastTurn        *TurnRecord            `json:"last_turn"`
	Queued          []MessageRecord        `json:"queued"`
	Waiting         *TurnWaitingState      `json:"waiting"`
	StreamingItems  []StreamingTextState   `json:"streaming_items"`
	Plan            []PlanStepState        `json:"plan"`
	Tools           []AgentToolState       `json:"tools"`
	FilesChanged    []AgentFileChangeState `json:"files_changed"`
	PendingQuestion *AgentQuestionState    `json:"pending_question"`
	Approvals       []ApprovalState        `json:"approvals"`
	Locks           []LockState            `json:"locks"`
	CatchUp         *CatchUpCardState      `json:"catch_up"`
	SideEffects     []SideEffectRecord     `json:"side_effects"`
	Jobs            []BuildJobRecord       `json:"jobs"`
	Signoffs        []SignOffRequestRecord `json:"signoffs"`
	Decisions       []DecisionRecord       `json:"decisions"`
	Interrupted     *InterruptedState      `json:"interrupted"`
	Presence        []MemberPresenceState  `json:"presence"`
	TypingMemberIDs []string               `json:"typing_member_ids"`
}

// ProtocolBase returns the embedded protocol state.
func (s ThreadState) ProtocolBase() BaseState { return s.BaseState }

// NewThreadState creates an empty initial ThreadState for the given concrete topic.
func NewThreadState(topic string) ThreadState {
	return ThreadState{
		BaseState:       BaseState{Topic: topic},
		Messages:        []MessageRecord{},
		Queued:          []MessageRecord{},
		StreamingItems:  []StreamingTextState{},
		Plan:            []PlanStepState{},
		Tools:           []AgentToolState{},
		FilesChanged:    []AgentFileChangeState{},
		Approvals:       []ApprovalState{},
		Locks:           []LockState{},
		SideEffects:     []SideEffectRecord{},
		Jobs:            []BuildJobRecord{},
		Signoffs:        []SignOffRequestRecord{},
		Decisions:       []DecisionRecord{},
		Presence:        []MemberPresenceState{},
		TypingMemberIDs: []string{},
	}
}

// Clone returns a deep copy of ThreadState so reducers never mutate caller state.
func (s ThreadState) Clone() ThreadState {
	cp := ThreadState{
		BaseState:       s.BaseState,
		Thread:          cloneThreadRecord(s.Thread),
		Messages:        cloneMessages(s.Messages),
		RunningTurn:     cloneTurnRecord(s.RunningTurn),
		LastTurn:        cloneTurnRecord(s.LastTurn),
		Queued:          cloneMessages(s.Queued),
		StreamingItems:  slices.Clone(s.StreamingItems),
		Plan:            slices.Clone(s.Plan),
		FilesChanged:    slices.Clone(s.FilesChanged),
		Locks:           slices.Clone(s.Locks),
		SideEffects:     slices.Clone(s.SideEffects),
		Jobs:            cloneBuildJobs(s.Jobs),
		Signoffs:        cloneSignOffs(s.Signoffs),
		Decisions:       slices.Clone(s.Decisions),
		Presence:        slices.Clone(s.Presence),
		TypingMemberIDs: cloneStrings(s.TypingMemberIDs),
	}
	if cp.StreamingItems == nil {
		cp.StreamingItems = []StreamingTextState{}
	}
	if cp.Plan == nil {
		cp.Plan = []PlanStepState{}
	}
	if cp.FilesChanged == nil {
		cp.FilesChanged = []AgentFileChangeState{}
	}
	if cp.Locks == nil {
		cp.Locks = []LockState{}
	}
	if cp.SideEffects == nil {
		cp.SideEffects = []SideEffectRecord{}
	}
	if cp.Decisions == nil {
		cp.Decisions = []DecisionRecord{}
	}
	if cp.Presence == nil {
		cp.Presence = []MemberPresenceState{}
	}
	if s.Waiting != nil {
		w := *s.Waiting
		if s.Waiting.Detail != nil {
			d := *s.Waiting.Detail
			d.WindowEndAt = cloneInt64Ptr(d.WindowEndAt)
			d.WindowStartAt = cloneInt64Ptr(d.WindowStartAt)
			d.EtaAt = cloneInt64Ptr(d.EtaAt)
			d.ExpectedDurationS = cloneInt64Ptr(d.ExpectedDurationS)
			d.NAhead = cloneInt32Ptr(d.NAhead)
			w.Detail = &d
		}
		cp.Waiting = &w
	}
	cp.Tools = make([]AgentToolState, 0, len(s.Tools))
	for _, t := range s.Tools {
		t.ExitCode = cloneInt32Ptr(t.ExitCode)
		cp.Tools = append(cp.Tools, t)
	}
	if s.PendingQuestion != nil {
		q := *s.PendingQuestion
		q.Options = cloneStrings(q.Options)
		cp.PendingQuestion = &q
	}
	cp.Approvals = make([]ApprovalState, 0, len(s.Approvals))
	for _, a := range s.Approvals {
		a.Deadline = cloneInt64Ptr(a.Deadline)
		cp.Approvals = append(cp.Approvals, a)
	}
	if s.CatchUp != nil {
		c := *s.CatchUp
		cp.CatchUp = &c
	}
	if s.Interrupted != nil {
		cp.Interrupted = &InterruptedState{
			Confirmed: cloneStrings(s.Interrupted.Confirmed),
			Uncertain: cloneStrings(s.Interrupted.Uncertain),
		}
	}
	return cp
}

// ReduceThread is the pure reference reducer for `thread:<id>` topics.
func ReduceThread(prev ThreadState, frame *guildhallv1.ServerFrame) ThreadState {
	if frame == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	switch f := frame.GetFrame().(type) {
	case *guildhallv1.ServerFrame_Snapshot:
		return reduceThreadSnapshot(prev, f.Snapshot)
	case *guildhallv1.ServerFrame_Event:
		return reduceThreadEvent(prev, f.Event)
	case *guildhallv1.ServerFrame_Batch:
		if f.Batch == nil || len(f.Batch.GetEvents()) == 0 {
			next := prev.Clone()
			next.LastOutcome = OutcomeIgnored
			return next
		}
		return reduceBatch(prev, f.Batch, reduceThreadEvent)
	case *guildhallv1.ServerFrame_Resync:
		next := prev.Clone()
		applyResyncFrame(&next.BaseState, f.Resync, TopicThread)
		return next
	case *guildhallv1.ServerFrame_PresenceUpdate:
		return reduceThreadPresence(prev, f.PresenceUpdate)
	case *guildhallv1.ServerFrame_TypingUpdate:
		return reduceThreadTyping(prev, f.TypingUpdate)
	default:
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
}

func threadIDFromState(s ThreadState) string {
	if s.Thread != nil && s.Thread.ID != "" {
		return s.Thread.ID
	}
	return strings.TrimPrefix(s.Topic, "thread:")
}

func reduceThreadSnapshot(prev ThreadState, snap *guildhallv1.Snapshot) ThreadState {
	if snap == nil || !checkTopicMatch(prev.Topic, snap.GetTopic(), TopicThread) {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	ts, ok := snap.GetState().(*guildhallv1.Snapshot_Thread)
	if !ok || ts.Thread == nil {
		next := prev.Clone()
		next.LastOutcome = OutcomeIgnored
		return next
	}
	data := ts.Thread
	next := NewThreadState(snap.GetTopic())
	next.BaseState = resetForSnapshot(snap.GetTopic(), snap.GetSeq())
	next.Thread = threadFromProto(data.GetThread())
	for _, m := range data.GetMessages() {
		next.Messages = append(next.Messages, messageFromProto(m))
	}
	next.RunningTurn = turnFromProto(data.GetRunningTurn())
	for _, m := range data.GetQueued() {
		next.Queued = append(next.Queued, messageFromProto(m))
	}
	if cu := data.GetCatchUp(); cu != nil {
		next.CatchUp = &CatchUpCardState{
			ThreadID:     cu.GetThreadId(),
			Text:         cu.GetText(),
			UpdatedAt:    cu.GetUpdatedAt(),
			UpdatedBy:    cu.GetUpdatedBy(),
			Version:      cu.GetVersion(),
			CoversUpToEq: cu.GetCoversUpToSeq(),
		}
	}
	for _, se := range data.GetOpenSideEffects() {
		next.SideEffects = append(next.SideEffects, sideEffectFromProto(se))
	}
	for _, j := range data.GetJobs() {
		next.Jobs = append(next.Jobs, buildJobFromProto(j))
	}
	for _, so := range data.GetSignoffs() {
		next.Signoffs = append(next.Signoffs, signOffFromProto(so))
	}
	return next
}

func reduceThreadPresence(prev ThreadState, p *guildhallv1.PresenceUpdate) ThreadState {
	next := prev.Clone()
	if p == nil || p.GetThreadId() == "" || (threadIDFromState(next) != "" && p.GetThreadId() != threadIDFromState(next)) {
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	pres := make([]MemberPresenceState, 0, len(p.GetMembers()))
	for _, m := range p.GetMembers() {
		pres = append(pres, MemberPresenceState{
			MemberID: m.GetMemberId(),
			State:    m.GetState().String(),
		})
	}
	slices.SortFunc(pres, func(a, b MemberPresenceState) int {
		return strings.Compare(a.MemberID, b.MemberID)
	})
	next.Presence = pres
	next.LastOutcome = OutcomeEphemeral
	return next
}

func reduceThreadTyping(prev ThreadState, t *guildhallv1.TypingUpdate) ThreadState {
	next := prev.Clone()
	if t == nil || t.GetThreadId() == "" || (threadIDFromState(next) != "" && t.GetThreadId() != threadIDFromState(next)) {
		next.LastOutcome = OutcomeIgnoredTopic
		return next
	}
	if mid := t.GetMemberId(); mid != "" && !slices.Contains(next.TypingMemberIDs, mid) {
		next.TypingMemberIDs = append(next.TypingMemberIDs, mid)
		slices.Sort(next.TypingMemberIDs)
	}
	next.LastOutcome = OutcomeEphemeral
	return next
}

func sideEffectFromProto(se *guildhallv1.SideEffect) SideEffectRecord {
	if se == nil {
		return SideEffectRecord{}
	}
	return SideEffectRecord{
		ID:          se.GetId(),
		OriginKind:  se.GetOriginKind(),
		OriginID:    se.GetOriginId(),
		ThreadID:    se.GetThreadId(),
		InitiatorID: se.GetInitiatorId(),
		Kind:        se.GetKind(),
		Target:      se.GetTarget(),
		State:       se.GetState().String(),
		Attempts:    se.GetAttempts(),
		Result:      se.GetResult(),
		CreatedAt:   se.GetCreatedAt(),
		UpdatedAt:   se.GetUpdatedAt(),
		ResolvedBy:  se.GetResolvedBy(),
		Resolution:  se.GetResolution(),
	}
}

func upsertMessage(list []MessageRecord, msg MessageRecord) []MessageRecord {
	for i := range list {
		if list[i].ID == msg.ID {
			list[i] = msg
			return list
		}
	}
	return append(list, msg)
}

func removeMessageByID(list []MessageRecord, id string) []MessageRecord {
	out := make([]MessageRecord, 0, len(list))
	for _, m := range list {
		if m.ID != id {
			out = append(out, m)
		}
	}
	return out
}

func removeString(list []string, val string) []string {
	if val == "" || len(list) == 0 {
		return list
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != val {
			out = append(out, s)
		}
	}
	return out
}

func touchThreadMeta(s *ThreadState, ev *guildhallv1.Event) {
	if s.Thread == nil {
		return
	}
	s.Thread.LastSeq = ev.GetSeq()
	if ev.GetAt() > 0 {
		s.Thread.UpdatedAt = ev.GetAt()
	}
}

func upsertThreadJob(list []BuildJobRecord, rec BuildJobRecord) []BuildJobRecord {
	for i := range list {
		if list[i].ID == rec.ID {
			list[i] = rec
			return list
		}
	}
	return append(list, rec)
}

func findThreadJob(list []BuildJobRecord, id string) *BuildJobRecord {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func reduceThreadEvent(prev ThreadState, ev *guildhallv1.Event) ThreadState {
	next := prev.Clone()
	if !eventGate(&next.BaseState, ev, TopicThread) {
		return next
	}

	switch p := ev.GetPayload().(type) {
	case *guildhallv1.Event_MessageAdded:
		if p.MessageAdded != nil && p.MessageAdded.GetMessage() != nil {
			msg := messageFromProto(p.MessageAdded.GetMessage())
			next.Messages = upsertMessage(next.Messages, msg)
			next.TypingMemberIDs = removeString(next.TypingMemberIDs, msg.SenderID)
			if msg.State == guildhallv1.MessageState_MESSAGE_STATE_QUEUED.String() {
				next.Queued = upsertMessage(next.Queued, msg)
				if next.Thread != nil {
					next.Thread.QueuedMessages = int32(len(next.Queued))
				}
			}
			if msg.Mode == guildhallv1.MessageMode_MESSAGE_MODE_STEER.String() && next.RunningTurn != nil {
				next.RunningTurn.State = guildhallv1.TurnState_TURN_STATE_STEERING.String()
			}
			if msg.Kind == guildhallv1.MessageKind_MESSAGE_KIND_PROMPT.String() && next.PendingQuestion != nil {
				next.PendingQuestion = nil
				if next.Thread != nil && next.Thread.Status == guildhallv1.ThreadStatus_THREAD_STATUS_NEEDS_INPUT.String() && next.RunningTurn != nil {
					next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING.String()
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MessageEdited:
		if p.MessageEdited != nil && p.MessageEdited.GetMessage() != nil {
			msg := messageFromProto(p.MessageEdited.GetMessage())
			next.Messages = upsertMessage(next.Messages, msg)
			for i := range next.Queued {
				if next.Queued[i].ID == msg.ID {
					next.Queued[i] = msg
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_MessageWithdrawn:
		if p.MessageWithdrawn != nil && p.MessageWithdrawn.GetMessage() != nil {
			msg := messageFromProto(p.MessageWithdrawn.GetMessage())
			if msg.State == guildhallv1.MessageState_MESSAGE_STATE_UNSPECIFIED.String() {
				msg.State = guildhallv1.MessageState_MESSAGE_STATE_WITHDRAWN.String()
			}
			next.Messages = upsertMessage(next.Messages, msg)
			next.Queued = removeMessageByID(next.Queued, msg.ID)
			if next.Thread != nil {
				next.Thread.QueuedMessages = int32(len(next.Queued))
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_QueueChanged:
		if p.QueueChanged != nil {
			byID := make(map[string]MessageRecord, len(next.Queued)+len(next.Messages))
			for _, m := range next.Messages {
				byID[m.ID] = m
			}
			for _, m := range next.Queued {
				byID[m.ID] = m
			}
			rebuilt := make([]MessageRecord, 0, len(p.QueueChanged.GetMessageIds()))
			for _, id := range p.QueueChanged.GetMessageIds() {
				if m, ok := byID[id]; ok {
					rebuilt = append(rebuilt, cloneMessage(m))
				} else {
					rebuilt = append(rebuilt, MessageRecord{
						ID:          id,
						ThreadID:    p.QueueChanged.GetThreadId(),
						State:       guildhallv1.MessageState_MESSAGE_STATE_QUEUED.String(),
						Attachments: []AttachmentState{},
						Reactions:   []ReactionState{},
					})
				}
			}
			next.Queued = rebuilt
			if next.Thread != nil {
				next.Thread.QueuedMessages = int32(len(next.Queued))
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TurnStarted:
		if p.TurnStarted != nil && p.TurnStarted.GetTurn() != nil {
			turn := turnFromProto(p.TurnStarted.GetTurn())
			next.RunningTurn = turn
			next.Waiting = nil
			next.PendingQuestion = nil
			next.Interrupted = nil
			next.StreamingItems = []StreamingTextState{}
			next.Plan = []PlanStepState{}
			next.Tools = []AgentToolState{}
			next.FilesChanged = []AgentFileChangeState{}
			if next.Thread != nil {
				next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING.String()
				next.Thread.WaitingReason = ""
			}
			if len(turn.MergedMessageSeqs) > 0 {
				merged := make(map[int64]bool, len(turn.MergedMessageSeqs))
				for _, s := range turn.MergedMessageSeqs {
					merged[s] = true
				}
				for i := range next.Messages {
					if merged[next.Messages[i].Seq] {
						next.Messages[i].State = guildhallv1.MessageState_MESSAGE_STATE_IN_TURN.String()
						next.Messages[i].TurnID = turn.ID
					}
				}
				rem := make([]MessageRecord, 0, len(next.Queued))
				for _, q := range next.Queued {
					if !merged[q.Seq] {
						rem = append(rem, q)
					}
				}
				next.Queued = rem
				if next.Thread != nil {
					next.Thread.QueuedMessages = int32(len(next.Queued))
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TurnWaiting:
		if p.TurnWaiting != nil {
			var detail *TurnWaitingDetailState
			if d := p.TurnWaiting.GetDetail(); d != nil {
				detail = &TurnWaitingDetailState{
					WindowEndAt:       cloneInt64Ptr(d.WindowEndAt),
					WindowStartAt:     cloneInt64Ptr(d.WindowStartAt),
					EtaAt:             cloneInt64Ptr(d.EtaAt),
					ExpectedDurationS: cloneInt64Ptr(d.ExpectedDurationS),
					NAhead:            cloneInt32Ptr(d.NAhead),
					StartedByName:     d.GetStartedByName(),
					ActionKey:         d.GetActionKey(),
					LockResource:      d.GetLockResource(),
					JobID:             d.GetJobId(),
				}
			}
			next.Waiting = &TurnWaitingState{
				TurnID: p.TurnWaiting.GetTurnId(),
				Reason: p.TurnWaiting.GetReason(),
				Detail: detail,
			}
			if next.RunningTurn != nil && (p.TurnWaiting.GetTurnId() == "" || next.RunningTurn.ID == p.TurnWaiting.GetTurnId()) {
				next.RunningTurn.State = guildhallv1.TurnState_TURN_STATE_WAITING.String()
			}
			if next.Thread != nil {
				next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_WAITING.String()
				next.Thread.WaitingReason = p.TurnWaiting.GetReason()
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_TurnEnded:
		if p.TurnEnded != nil && p.TurnEnded.GetTurn() != nil {
			turn := turnFromProto(p.TurnEnded.GetTurn())
			next.LastTurn = turn
			next.RunningTurn = nil
			next.Waiting = nil
			next.PendingQuestion = nil
			next.StreamingItems = []StreamingTextState{}
			if next.Thread != nil {
				next.Thread.WaitingReason = ""
				switch p.TurnEnded.GetTurn().GetState() {
				case guildhallv1.TurnState_TURN_STATE_STOPPED:
					next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_STOPPED.String()
				case guildhallv1.TurnState_TURN_STATE_INTERRUPTED:
					next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_INTERRUPTED.String()
				default:
					next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_IDLE.String()
				}
			}
			if p.TurnEnded.GetTurn().GetState() == guildhallv1.TurnState_TURN_STATE_COMPLETED {
				for i := range next.Messages {
					if next.Messages[i].TurnID == turn.ID && next.Messages[i].State == guildhallv1.MessageState_MESSAGE_STATE_IN_TURN.String() {
						next.Messages[i].State = guildhallv1.MessageState_MESSAGE_STATE_ANSWERED.String()
					}
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentTextDelta:
		if p.AgentTextDelta != nil {
			itemID := p.AgentTextDelta.GetItemId()
			found := false
			for i := range next.StreamingItems {
				if next.StreamingItems[i].ItemID == itemID && next.StreamingItems[i].Kind == "text" {
					next.StreamingItems[i].Text += p.AgentTextDelta.GetText()
					found = true
					break
				}
			}
			if !found {
				next.StreamingItems = append(next.StreamingItems, StreamingTextState{
					TurnID: p.AgentTextDelta.GetTurnId(),
					ItemID: itemID,
					Kind:   "text",
					Text:   p.AgentTextDelta.GetText(),
				})
			}
			if next.RunningTurn != nil && (next.RunningTurn.State == guildhallv1.TurnState_TURN_STATE_STEERING.String() || next.RunningTurn.State == guildhallv1.TurnState_TURN_STATE_WAITING.String()) {
				next.RunningTurn.State = guildhallv1.TurnState_TURN_STATE_RUNNING.String()
			}
			if next.Waiting != nil {
				next.Waiting = nil
				if next.Thread != nil {
					next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_RUNNING.String()
					next.Thread.WaitingReason = ""
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentTextFinal:
		if p.AgentTextFinal != nil {
			itemID := p.AgentTextFinal.GetItemId()
			rem := make([]StreamingTextState, 0, len(next.StreamingItems))
			for _, it := range next.StreamingItems {
				if it.ItemID == itemID && it.Kind == "text" {
					continue
				}
				rem = append(rem, it)
			}
			next.StreamingItems = rem
			if msgID := p.AgentTextFinal.GetMessageId(); msgID != "" {
				next.Messages = upsertMessage(next.Messages, MessageRecord{
					ID:          msgID,
					ThreadID:    threadIDFromState(next),
					Seq:         ev.GetSeq(),
					Kind:        guildhallv1.MessageKind_MESSAGE_KIND_AGENT.String(),
					Mode:        guildhallv1.MessageMode_MESSAGE_MODE_UNSPECIFIED.String(),
					State:       guildhallv1.MessageState_MESSAGE_STATE_ANSWERED.String(),
					Text:        p.AgentTextFinal.GetText(),
					Attachments: []AttachmentState{},
					TurnID:      p.AgentTextFinal.GetTurnId(),
					CreatedAt:   ev.GetAt(),
					Reactions:   []ReactionState{},
				})
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentReasoningSummary:
		if p.AgentReasoningSummary != nil {
			itemID := p.AgentReasoningSummary.GetItemId()
			found := false
			for i := range next.StreamingItems {
				if next.StreamingItems[i].ItemID == itemID && next.StreamingItems[i].Kind == "reasoning" {
					next.StreamingItems[i].Text = p.AgentReasoningSummary.GetText()
					found = true
					break
				}
			}
			if !found {
				next.StreamingItems = append(next.StreamingItems, StreamingTextState{
					TurnID: p.AgentReasoningSummary.GetTurnId(),
					ItemID: itemID,
					Kind:   "reasoning",
					Text:   p.AgentReasoningSummary.GetText(),
				})
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentPlan:
		if p.AgentPlan != nil {
			steps := make([]PlanStepState, 0, len(p.AgentPlan.GetSteps()))
			for _, st := range p.AgentPlan.GetSteps() {
				steps = append(steps, PlanStepState{
					Title: st.GetTitle(),
					State: st.GetState(),
				})
			}
			next.Plan = steps
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentToolStarted:
		if p.AgentToolStarted != nil {
			upsertTool(&next, p.AgentToolStarted)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentToolUpdated:
		if p.AgentToolUpdated != nil {
			upsertTool(&next, p.AgentToolUpdated)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentToolEnded:
		if p.AgentToolEnded != nil {
			upsertTool(&next, p.AgentToolEnded)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentTerminalOutput:
		if p.AgentTerminalOutput != nil {
			callID := p.AgentTerminalOutput.GetCallId()
			idx := -1
			for i := range next.Tools {
				if next.Tools[i].CallID == callID {
					idx = i
					break
				}
			}
			if idx == -1 {
				next.Tools = append(next.Tools, AgentToolState{
					TurnID: p.AgentTerminalOutput.GetTurnId(),
					CallID: callID,
					State:  "running",
				})
				idx = len(next.Tools) - 1
			}
			existing, _ := base64.StdEncoding.DecodeString(next.Tools[idx].TerminalOutputBase64)
			combined := append(existing, p.AgentTerminalOutput.GetData()...)
			next.Tools[idx].TerminalOutputBase64 = base64.StdEncoding.EncodeToString(combined)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentFileChanged:
		if p.AgentFileChanged != nil {
			fc := AgentFileChangeState{
				TurnID:    p.AgentFileChanged.GetTurnId(),
				Path:      p.AgentFileChanged.GetPath(),
				Change:    p.AgentFileChanged.GetChange(),
				Additions: p.AgentFileChanged.GetAdditions(),
				Deletions: p.AgentFileChanged.GetDeletions(),
			}
			found := false
			for i := range next.FilesChanged {
				if next.FilesChanged[i].Path == fc.Path {
					next.FilesChanged[i] = fc
					found = true
					break
				}
			}
			if !found {
				next.FilesChanged = append(next.FilesChanged, fc)
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentUsage:
		if p.AgentUsage != nil && next.RunningTurn != nil {
			if p.AgentUsage.GetTurnId() == "" || next.RunningTurn.ID == p.AgentUsage.GetTurnId() {
				next.RunningTurn.TokensIn = p.AgentUsage.GetTokensIn()
				next.RunningTurn.TokensOut = p.AgentUsage.GetTokensOut()
				next.RunningTurn.CostMicro = p.AgentUsage.GetCostMicro()
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_AgentQuestion:
		if p.AgentQuestion != nil {
			next.PendingQuestion = &AgentQuestionState{
				TurnID:   p.AgentQuestion.GetTurnId(),
				Question: p.AgentQuestion.GetQuestion(),
				Options:  cloneStrings(p.AgentQuestion.GetOptions()),
			}
			if next.Thread != nil {
				next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_NEEDS_INPUT.String()
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ApprovalRequested:
		if p.ApprovalRequested != nil {
			upsertApproval(&next, p.ApprovalRequested)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ApprovalUpdated:
		if p.ApprovalUpdated != nil {
			upsertApproval(&next, p.ApprovalUpdated)
			touchThreadMeta(&next, ev)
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
			touchThreadMeta(&next, ev)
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
			touchThreadMeta(&next, ev)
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
			touchThreadMeta(&next, ev)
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
			touchThreadMeta(&next, ev)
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
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_BuildJobRouted:
		if p.BuildJobRouted != nil {
			if j := findThreadJob(next.Jobs, p.BuildJobRouted.GetJobId()); j != nil {
				applyBuildJobRouted(j, p.BuildJobRouted)
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_LockWaiting:
		if p.LockWaiting != nil {
			upsertLock(&next, LockState{
				Resource:      p.LockWaiting.GetResource(),
				State:         "waiting",
				HolderTurnID:  p.LockWaiting.GetHolderTurnId(),
				FencingToken:  p.LockWaiting.GetFencingToken(),
				WaitingTurnID: p.LockWaiting.GetWaitingTurnId(),
			})
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_LockAcquired:
		if p.LockAcquired != nil {
			upsertLock(&next, LockState{
				Resource:      p.LockAcquired.GetResource(),
				State:         "held",
				HolderTurnID:  p.LockAcquired.GetHolderTurnId(),
				FencingToken:  p.LockAcquired.GetFencingToken(),
				WaitingTurnID: "",
			})
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_LockReleased:
		if p.LockReleased != nil {
			rem := make([]LockState, 0, len(next.Locks))
			for _, l := range next.Locks {
				if l.Resource != p.LockReleased.GetResource() {
					rem = append(rem, l)
				}
			}
			next.Locks = rem
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SideEffectPlanned:
		if p.SideEffectPlanned != nil && p.SideEffectPlanned.GetSideEffect() != nil {
			upsertSideEffect(&next, sideEffectFromProto(p.SideEffectPlanned.GetSideEffect()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SideEffectConfirmed:
		if p.SideEffectConfirmed != nil && p.SideEffectConfirmed.GetSideEffect() != nil {
			upsertSideEffect(&next, sideEffectFromProto(p.SideEffectConfirmed.GetSideEffect()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SideEffectFailed:
		if p.SideEffectFailed != nil && p.SideEffectFailed.GetSideEffect() != nil {
			upsertSideEffect(&next, sideEffectFromProto(p.SideEffectFailed.GetSideEffect()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_SideEffectUncertain:
		if p.SideEffectUncertain != nil && p.SideEffectUncertain.GetSideEffect() != nil {
			upsertSideEffect(&next, sideEffectFromProto(p.SideEffectUncertain.GetSideEffect()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_CatchupUpdated:
		if p.CatchupUpdated != nil && p.CatchupUpdated.GetCard() != nil {
			c := p.CatchupUpdated.GetCard()
			next.CatchUp = &CatchUpCardState{
				ThreadID:     c.GetThreadId(),
				Text:         c.GetText(),
				UpdatedAt:    c.GetUpdatedAt(),
				UpdatedBy:    c.GetUpdatedBy(),
				Version:      c.GetVersion(),
				CoversUpToEq: c.GetCoversUpToSeq(),
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_CommentAdded:
		if p.CommentAdded != nil && p.CommentAdded.GetMessage() != nil {
			msg := messageFromProto(p.CommentAdded.GetMessage())
			next.Messages = upsertMessage(next.Messages, msg)
			next.TypingMemberIDs = removeString(next.TypingMemberIDs, msg.SenderID)
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ReactionChanged:
		if p.ReactionChanged != nil {
			for i := range next.Messages {
				if next.Messages[i].ID == p.ReactionChanged.GetMessageId() {
					next.Messages[i].Reactions = reactionsFromProto(p.ReactionChanged.GetReactions())
					break
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_DecisionPinned:
		if p.DecisionPinned != nil && p.DecisionPinned.GetDecision() != nil {
			d := p.DecisionPinned.GetDecision()
			rec := DecisionRecord{
				ID:        d.GetId(),
				ThreadID:  d.GetThreadId(),
				MessageID: d.GetMessageId(),
				What:      d.GetWhat(),
				Why:       d.GetWhy(),
				Who:       d.GetWho(),
				At:        d.GetAt(),
			}
			found := false
			for i := range next.Decisions {
				if next.Decisions[i].ID == rec.ID {
					next.Decisions[i] = rec
					found = true
					break
				}
			}
			if !found {
				next.Decisions = append(next.Decisions, rec)
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadRenamed:
		if p.ThreadRenamed != nil && p.ThreadRenamed.GetThread() != nil {
			if next.Thread == nil {
				next.Thread = threadFromProto(p.ThreadRenamed.GetThread())
			} else {
				next.Thread.Title = p.ThreadRenamed.GetThread().GetTitle()
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadStatus:
		if p.ThreadStatus != nil && p.ThreadStatus.GetThread() != nil {
			t := p.ThreadStatus.GetThread()
			if next.Thread == nil {
				next.Thread = threadFromProto(t)
			} else {
				next.Thread.Status = t.GetStatus().String()
				next.Thread.WaitingReason = t.GetWaitingReason()
			}
			if t.GetStatus() != guildhallv1.ThreadStatus_THREAD_STATUS_WAITING {
				next.Waiting = nil
			}
			if t.GetStatus() != guildhallv1.ThreadStatus_THREAD_STATUS_INTERRUPTED {
				next.Interrupted = nil
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadInterrupted:
		if p.ThreadInterrupted != nil {
			next.Interrupted = &InterruptedState{
				Confirmed: cloneStrings(p.ThreadInterrupted.GetConfirmed()),
				Uncertain: cloneStrings(p.ThreadInterrupted.GetUncertain()),
			}
			if next.Thread != nil {
				next.Thread.Status = guildhallv1.ThreadStatus_THREAD_STATUS_INTERRUPTED.String()
				next.Thread.WaitingReason = ""
			}
			if next.RunningTurn != nil {
				ended := cloneTurnRecord(next.RunningTurn)
				ended.State = guildhallv1.TurnState_TURN_STATE_INTERRUPTED.String()
				next.LastTurn = ended
				next.RunningTurn = nil
			}
			next.Waiting = nil
			next.PendingQuestion = nil
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ThreadMovedToProject:
		if p.ThreadMovedToProject != nil && p.ThreadMovedToProject.GetThread() != nil {
			t := p.ThreadMovedToProject.GetThread()
			if next.Thread == nil {
				next.Thread = threadFromProto(t)
			} else {
				next.Thread.ProjectID = t.GetProjectId()
				next.Thread.Visibility = t.GetVisibility().String()
				if t.GetTitle() != "" {
					next.Thread.Title = t.GetTitle()
				}
			}
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ReleaseSignoffRequested:
		if p.ReleaseSignoffRequested != nil && p.ReleaseSignoffRequested.GetRequest() != nil {
			upsertSignOff(&next.Signoffs, signOffFromProto(p.ReleaseSignoffRequested.GetRequest()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	case *guildhallv1.Event_ReleaseSignoffUpdated:
		if p.ReleaseSignoffUpdated != nil && p.ReleaseSignoffUpdated.GetRequest() != nil {
			upsertSignOff(&next.Signoffs, signOffFromProto(p.ReleaseSignoffUpdated.GetRequest()))
			touchThreadMeta(&next, ev)
		}
		next.LastOutcome = OutcomeApplied

	default:
		// Forward-compatible handling for unknown future event types (Dev Plan §2.5):
		// LastSeq was already advanced by eventGate; domain state remains untouched.
		next.LastOutcome = OutcomeUnknownEvent
	}

	return next
}

func upsertTool(s *ThreadState, t *guildhallv1.AgentTool) {
	callID := t.GetCallId()
	for i := range s.Tools {
		if s.Tools[i].CallID == callID {
			if t.GetTurnId() != "" {
				s.Tools[i].TurnID = t.GetTurnId()
			}
			if t.GetTool() != "" {
				s.Tools[i].Tool = t.GetTool()
			}
			if t.GetTitle() != "" {
				s.Tools[i].Title = t.GetTitle()
			}
			if t.GetInputSummary() != "" {
				s.Tools[i].InputSummary = t.GetInputSummary()
			}
			if t.GetOutputSummary() != "" {
				s.Tools[i].OutputSummary = t.GetOutputSummary()
			}
			if t.GetState() != "" {
				s.Tools[i].State = t.GetState()
			}
			if t.ExitCode != nil {
				s.Tools[i].ExitCode = cloneInt32Ptr(t.ExitCode)
			}
			return
		}
	}
	s.Tools = append(s.Tools, AgentToolState{
		TurnID:        t.GetTurnId(),
		CallID:        callID,
		Tool:          t.GetTool(),
		Title:         t.GetTitle(),
		InputSummary:  t.GetInputSummary(),
		OutputSummary: t.GetOutputSummary(),
		State:         t.GetState(),
		ExitCode:      cloneInt32Ptr(t.ExitCode),
	})
}

func upsertApproval(s *ThreadState, a *guildhallv1.ApprovalPayload) {
	rec := ApprovalState{
		ApprovalID:     a.GetApprovalId(),
		Category:       a.GetCategory(),
		State:          a.GetState(),
		FeishuInstance: a.GetFeishuInstance(),
		Deadline:       cloneInt64Ptr(a.Deadline),
		Summary:        a.GetSummary(),
	}
	for i := range s.Approvals {
		if s.Approvals[i].ApprovalID == rec.ApprovalID {
			s.Approvals[i] = rec
			return
		}
	}
	s.Approvals = append(s.Approvals, rec)
}

func upsertLock(s *ThreadState, l LockState) {
	for i := range s.Locks {
		if s.Locks[i].Resource == l.Resource {
			s.Locks[i] = l
			return
		}
	}
	s.Locks = append(s.Locks, l)
}

func upsertSideEffect(s *ThreadState, se SideEffectRecord) {
	for i := range s.SideEffects {
		if s.SideEffects[i].ID == se.ID {
			s.SideEffects[i] = se
			return
		}
	}
	s.SideEffects = append(s.SideEffects, se)
}

func upsertSignOff(list *[]SignOffRequestRecord, rec SignOffRequestRecord) {
	for i := range *list {
		if (*list)[i].RequestID == rec.RequestID {
			(*list)[i] = rec
			return
		}
	}
	*list = append(*list, rec)
}
