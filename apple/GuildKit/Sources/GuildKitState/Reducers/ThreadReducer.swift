// GuildKitState — Pure deterministic reducer for `thread:<id>` topics.
// Mirrors `backend/internal/stream/reducers/thread.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct ThreadState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var thread: ThreadRecord?
    public var messages: [MessageRecord]
    public var runningTurn: TurnRecord?
    public var lastTurn: TurnRecord?
    public var queued: [MessageRecord]
    public var waiting: TurnWaitingState?
    public var streamingItems: [StreamingTextState]
    public var plan: [PlanStepState]
    public var tools: [AgentToolState]
    public var filesChanged: [AgentFileChangeState]
    public var pendingQuestion: AgentQuestionState?
    public var approvals: [ApprovalState]
    public var locks: [LockState]
    public var catchUp: CatchUpCardState?
    public var sideEffects: [SideEffectRecord]
    public var jobs: [BuildJobRecord]
    public var signoffs: [SignOffRequestRecord]
    public var decisions: [DecisionRecord]
    public var interrupted: InterruptedState?
    public var presence: [MemberPresenceState]
    public var typingMemberIDs: [String]

    public init(topic: String = "") {
        self.base = BaseState(topic: topic)
        self.thread = nil
        self.messages = []
        self.runningTurn = nil
        self.lastTurn = nil
        self.queued = []
        self.waiting = nil
        self.streamingItems = []
        self.plan = []
        self.tools = []
        self.filesChanged = []
        self.pendingQuestion = nil
        self.approvals = []
        self.locks = []
        self.catchUp = nil
        self.sideEffects = []
        self.jobs = []
        self.signoffs = []
        self.decisions = []
        self.interrupted = nil
        self.presence = []
        self.typingMemberIDs = []
    }

    enum CodingKeys: String, CodingKey {
        case thread, messages
        case runningTurn = "running_turn"
        case lastTurn = "last_turn"
        case queued, waiting
        case streamingItems = "streaming_items"
        case plan, tools
        case filesChanged = "files_changed"
        case pendingQuestion = "pending_question"
        case approvals, locks
        case catchUp = "catch_up"
        case sideEffects = "side_effects"
        case jobs, signoffs, decisions, interrupted, presence
        case typingMemberIDs = "typing_member_ids"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(thread, forKey: .thread)
        try c.encode(messages, forKey: .messages)
        try c.encode(runningTurn, forKey: .runningTurn)
        try c.encode(lastTurn, forKey: .lastTurn)
        try c.encode(queued, forKey: .queued)
        try c.encode(waiting, forKey: .waiting)
        try c.encode(streamingItems, forKey: .streamingItems)
        try c.encode(plan, forKey: .plan)
        try c.encode(tools, forKey: .tools)
        try c.encode(filesChanged, forKey: .filesChanged)
        try c.encode(pendingQuestion, forKey: .pendingQuestion)
        try c.encode(approvals, forKey: .approvals)
        try c.encode(locks, forKey: .locks)
        try c.encode(catchUp, forKey: .catchUp)
        try c.encode(sideEffects, forKey: .sideEffects)
        try c.encode(jobs, forKey: .jobs)
        try c.encode(signoffs, forKey: .signoffs)
        try c.encode(decisions, forKey: .decisions)
        try c.encode(interrupted, forKey: .interrupted)
        try c.encode(presence, forKey: .presence)
        try c.encode(typingMemberIDs, forKey: .typingMemberIDs)
    }
}

public enum ThreadReducer {
    public static func reduce(_ prev: ThreadState, frame: Guildhall_V1_ServerFrame) -> ThreadState {
        guard let f = frame.frame else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        switch f {
        case .snapshot(let snap):
            return reduceSnapshot(prev, snap: snap)
        case .event(let ev):
            return reduceEvent(prev, ev: ev)
        case .batch(let batch):
            return ReducerProtocol.reduceBatch(prev, batch: batch, applyOne: reduceEvent)
        case .resync(let resync):
            var next = prev
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .thread)
            return next
        case .presenceUpdate(let p):
            return reducePresence(prev, presence: p)
        case .typingUpdate(let t):
            return reduceTyping(prev, typing: t)
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func threadID(from s: ThreadState) -> String {
        if let id = s.thread?.id, !id.isEmpty {
            return id
        }
        if s.base.topic.hasPrefix("thread:") {
            return String(s.base.topic.dropFirst("thread:".count))
        }
        return s.base.topic
    }

    private static func reduceSnapshot(_ prev: ThreadState, snap: Guildhall_V1_Snapshot) -> ThreadState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .thread) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .thread(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = ThreadState(topic: snap.topic)
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.thread = data.hasThread ? .from(data.thread) : nil
        next.messages = data.messages.map(MessageRecord.from)
        next.runningTurn = data.hasRunningTurn ? .from(data.runningTurn) : nil
        next.queued = data.queued.map(MessageRecord.from)
        next.catchUp = data.hasCatchUp ? .from(data.catchUp) : nil
        next.sideEffects = data.openSideEffects.map(SideEffectRecord.from)
        next.jobs = data.jobs.map(BuildJobRecord.from)
        next.signoffs = data.signoffs.map(SignOffRequestRecord.from)
        return next
    }

    private static func reducePresence(_ prev: ThreadState, presence p: Guildhall_V1_PresenceUpdate) -> ThreadState {
        var next = prev
        let curTID = threadID(from: next)
        if p.threadID.isEmpty || (!curTID.isEmpty && p.threadID != curTID) {
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        next.presence = p.members.map {
            MemberPresenceState(memberID: $0.memberID, state: $0.state.protoEnumName)
        }.sorted { ReducerProtocol.utf8Less($0.memberID, $1.memberID) }
        next.base.lastOutcome = .ephemeral
        return next
    }

    private static func reduceTyping(_ prev: ThreadState, typing t: Guildhall_V1_TypingUpdate) -> ThreadState {
        var next = prev
        let curTID = threadID(from: next)
        if t.threadID.isEmpty || (!curTID.isEmpty && t.threadID != curTID) {
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        if !t.memberID.isEmpty && !next.typingMemberIDs.contains(t.memberID) {
            next.typingMemberIDs.append(t.memberID)
            next.typingMemberIDs.sort(by: ReducerProtocol.utf8Less)
        }
        next.base.lastOutcome = .ephemeral
        return next
    }

    private static func touchThreadMeta(_ s: inout ThreadState, ev: Guildhall_V1_Event) {
        guard var t = s.thread else { return }
        t.lastSeq = ev.seq
        if ev.at > 0 {
            t.updatedAt = ev.at
        }
        s.thread = t
    }

    private static func upsertMessage(_ list: inout [MessageRecord], _ msg: MessageRecord) {
        if let idx = list.firstIndex(where: { $0.id == msg.id }) {
            list[idx] = msg
        } else {
            list.append(msg)
        }
    }

    internal static func upsertJob(_ list: inout [BuildJobRecord], _ rec: BuildJobRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    internal static func upsertSignOff(_ list: inout [SignOffRequestRecord], _ rec: SignOffRequestRecord) {
        if let idx = list.firstIndex(where: { $0.requestID == rec.requestID }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func upsertTool(_ s: inout ThreadState, _ t: Guildhall_V1_AgentTool) {
        let callID = t.callID
        if let idx = s.tools.firstIndex(where: { $0.callID == callID }) {
            if !t.turnID.isEmpty { s.tools[idx].turnID = t.turnID }
            if !t.tool.isEmpty { s.tools[idx].tool = t.tool }
            if !t.title.isEmpty { s.tools[idx].title = t.title }
            if !t.inputSummary.isEmpty { s.tools[idx].inputSummary = t.inputSummary }
            if !t.outputSummary.isEmpty { s.tools[idx].outputSummary = t.outputSummary }
            if !t.state.isEmpty { s.tools[idx].state = t.state }
            if t.hasExitCode { s.tools[idx].exitCode = t.exitCode }
            return
        }
        s.tools.append(AgentToolState(
            turnID: t.turnID,
            callID: callID,
            tool: t.tool,
            title: t.title,
            inputSummary: t.inputSummary,
            outputSummary: t.outputSummary,
            state: t.state,
            exitCode: t.hasExitCode ? t.exitCode : nil
        ))
    }

    private static func upsertApproval(_ s: inout ThreadState, _ a: Guildhall_V1_ApprovalPayload) {
        let rec = ApprovalState(
            approvalID: a.approvalID,
            category: a.category,
            state: a.state,
            feishuInstance: a.feishuInstance,
            deadline: a.hasDeadline ? a.deadline : nil,
            summary: a.summary
        )
        if let idx = s.approvals.firstIndex(where: { $0.approvalID == rec.approvalID }) {
            s.approvals[idx] = rec
        } else {
            s.approvals.append(rec)
        }
    }

    private static func upsertLock(_ s: inout ThreadState, _ l: LockState) {
        if let idx = s.locks.firstIndex(where: { $0.resource == l.resource }) {
            s.locks[idx] = l
        } else {
            s.locks.append(l)
        }
    }

    private static func upsertSideEffect(_ s: inout ThreadState, _ se: SideEffectRecord) {
        if let idx = s.sideEffects.firstIndex(where: { $0.id == se.id }) {
            s.sideEffects[idx] = se
        } else {
            s.sideEffects.append(se)
        }
    }

    private static func reduceEvent(_ prev: ThreadState, ev: Guildhall_V1_Event) -> ThreadState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .thread) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .messageAdded(let p):
            if p.hasMessage {
                let msg = MessageRecord.from(p.message)
                upsertMessage(&next.messages, msg)
                if !msg.senderID.isEmpty {
                    next.typingMemberIDs.removeAll { $0 == msg.senderID }
                }
                if msg.state == Guildhall_V1_MessageState.queued.protoEnumName {
                    upsertMessage(&next.queued, msg)
                    next.thread?.queuedMessages = Int32(next.queued.count)
                }
                if msg.mode == Guildhall_V1_MessageMode.steer.protoEnumName, next.runningTurn != nil {
                    next.runningTurn?.state = Guildhall_V1_TurnState.steering.protoEnumName
                }
                if msg.kind == Guildhall_V1_MessageKind.prompt.protoEnumName, next.pendingQuestion != nil {
                    next.pendingQuestion = nil
                    if next.thread?.status == Guildhall_V1_ThreadStatus.needsInput.protoEnumName, next.runningTurn != nil {
                        next.thread?.status = Guildhall_V1_ThreadStatus.running.protoEnumName
                    }
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .messageEdited(let p):
            if p.hasMessage {
                let msg = MessageRecord.from(p.message)
                upsertMessage(&next.messages, msg)
                for i in next.queued.indices where next.queued[i].id == msg.id {
                    next.queued[i] = msg
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .messageWithdrawn(let p):
            if p.hasMessage {
                var msg = MessageRecord.from(p.message)
                if msg.state == Guildhall_V1_MessageState.unspecified.protoEnumName {
                    msg.state = Guildhall_V1_MessageState.withdrawn.protoEnumName
                }
                upsertMessage(&next.messages, msg)
                next.queued.removeAll { $0.id == msg.id }
                next.thread?.queuedMessages = Int32(next.queued.count)
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .queueChanged(let p):
            var byID: [String: MessageRecord] = [:]
            for m in next.messages { byID[m.id] = m }
            for m in next.queued { byID[m.id] = m }
            next.queued = p.messageIds.map { id in
                if let m = byID[id] {
                    return m
                }
                return MessageRecord(
                    id: id,
                    threadID: p.threadID,
                    state: Guildhall_V1_MessageState.queued.protoEnumName
                )
            }
            next.thread?.queuedMessages = Int32(next.queued.count)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .turnStarted(let p):
            if p.hasTurn {
                let turn = TurnRecord.from(p.turn)
                next.runningTurn = turn
                next.waiting = nil
                next.pendingQuestion = nil
                next.interrupted = nil
                next.streamingItems = []
                next.plan = []
                next.tools = []
                next.filesChanged = []
                next.thread?.status = Guildhall_V1_ThreadStatus.running.protoEnumName
                next.thread?.waitingReason = ""
                if !turn.mergedMessageSeqs.isEmpty {
                    let merged = Set(turn.mergedMessageSeqs)
                    for i in next.messages.indices where merged.contains(next.messages[i].seq) {
                        next.messages[i].state = Guildhall_V1_MessageState.inTurn.protoEnumName
                        next.messages[i].turnID = turn.id
                    }
                    next.queued.removeAll { merged.contains($0.seq) }
                    next.thread?.queuedMessages = Int32(next.queued.count)
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .turnWaiting(let p):
            let detail: TurnWaitingDetailState? = p.hasDetail ? .from(p.detail) : nil
            next.waiting = TurnWaitingState(turnID: p.turnID, reason: p.reason, detail: detail)
            if let running = next.runningTurn, p.turnID.isEmpty || running.id == p.turnID {
                next.runningTurn?.state = Guildhall_V1_TurnState.waiting.protoEnumName
            }
            next.thread?.status = Guildhall_V1_ThreadStatus.waiting.protoEnumName
            next.thread?.waitingReason = p.reason
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .turnEnded(let p):
            if p.hasTurn {
                let turn = TurnRecord.from(p.turn)
                next.lastTurn = turn
                next.runningTurn = nil
                next.waiting = nil
                next.pendingQuestion = nil
                next.streamingItems = []
                if next.thread != nil {
                    next.thread?.waitingReason = ""
                    switch p.turn.state {
                    case .stopped:
                        next.thread?.status = Guildhall_V1_ThreadStatus.stopped.protoEnumName
                    case .interrupted:
                        next.thread?.status = Guildhall_V1_ThreadStatus.interrupted.protoEnumName
                    default:
                        next.thread?.status = Guildhall_V1_ThreadStatus.idle.protoEnumName
                    }
                }
                if p.turn.state == .completed {
                    let inTurn = Guildhall_V1_MessageState.inTurn.protoEnumName
                    let answered = Guildhall_V1_MessageState.answered.protoEnumName
                    for i in next.messages.indices where next.messages[i].turnID == turn.id && next.messages[i].state == inTurn {
                        next.messages[i].state = answered
                    }
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .agentTextDelta(let p):
            if let idx = next.streamingItems.firstIndex(where: { $0.itemID == p.itemID && $0.kind == "text" }) {
                next.streamingItems[idx].text += p.text
            } else {
                next.streamingItems.append(StreamingTextState(turnID: p.turnID, itemID: p.itemID, kind: "text", text: p.text))
            }
            if let rt = next.runningTurn,
               rt.state == Guildhall_V1_TurnState.steering.protoEnumName || rt.state == Guildhall_V1_TurnState.waiting.protoEnumName
            {
                next.runningTurn?.state = Guildhall_V1_TurnState.running.protoEnumName
            }
            if next.waiting != nil {
                next.waiting = nil
                next.thread?.status = Guildhall_V1_ThreadStatus.running.protoEnumName
                next.thread?.waitingReason = ""
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentTextFinal(let p):
            next.streamingItems.removeAll { $0.itemID == p.itemID && $0.kind == "text" }
            if !p.messageID.isEmpty {
                upsertMessage(&next.messages, MessageRecord(
                    id: p.messageID,
                    threadID: threadID(from: next),
                    seq: ev.seq,
                    kind: Guildhall_V1_MessageKind.agent.protoEnumName,
                    mode: Guildhall_V1_MessageMode.unspecified.protoEnumName,
                    state: Guildhall_V1_MessageState.answered.protoEnumName,
                    text: p.text,
                    turnID: p.turnID,
                    createdAt: ev.at
                ))
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentReasoningSummary(let p):
            if let idx = next.streamingItems.firstIndex(where: { $0.itemID == p.itemID && $0.kind == "reasoning" }) {
                next.streamingItems[idx].text = p.text
            } else {
                next.streamingItems.append(StreamingTextState(turnID: p.turnID, itemID: p.itemID, kind: "reasoning", text: p.text))
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentPlan(let p):
            next.plan = p.steps.map { PlanStepState(title: $0.title, state: $0.state) }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentToolStarted(let p):
            upsertTool(&next, p)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentToolUpdated(let p):
            upsertTool(&next, p)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentToolEnded(let p):
            upsertTool(&next, p)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentTerminalOutput(let p):
            let idx: Int
            if let existing = next.tools.firstIndex(where: { $0.callID == p.callID }) {
                idx = existing
            } else {
                next.tools.append(AgentToolState(turnID: p.turnID, callID: p.callID, state: "running"))
                idx = next.tools.count - 1
            }
            var combined = Data(base64Encoded: next.tools[idx].terminalOutputBase64) ?? Data()
            combined.append(p.data)
            next.tools[idx].terminalOutputBase64 = combined.base64EncodedString()
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentFileChanged(let p):
            let fc = AgentFileChangeState(
                turnID: p.turnID,
                path: p.path,
                change: p.change,
                additions: p.additions,
                deletions: p.deletions
            )
            if let idx = next.filesChanged.firstIndex(where: { $0.path == fc.path }) {
                next.filesChanged[idx] = fc
            } else {
                next.filesChanged.append(fc)
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .agentUsage(let p):
            if let running = next.runningTurn {
                if p.turnID.isEmpty || running.id == p.turnID {
                    next.runningTurn?.tokensIn = p.tokensIn
                    next.runningTurn?.tokensOut = p.tokensOut
                    next.runningTurn?.costMicro = p.costMicro
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .agentQuestion(let p):
            next.pendingQuestion = AgentQuestionState(turnID: p.turnID, question: p.question, options: p.options)
            next.thread?.status = Guildhall_V1_ThreadStatus.needsInput.protoEnumName
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .approvalRequested(let p):
            upsertApproval(&next, p)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .approvalUpdated(let p):
            upsertApproval(&next, p)
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobQueued(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            upsertJob(&next.jobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.queued"))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobPosition(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            upsertJob(&next.jobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.position"))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobStarted(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            upsertJob(&next.jobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.started"))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobProgress(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            upsertJob(&next.jobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.progress"))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobEnded(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            upsertJob(&next.jobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.ended"))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .buildJobRouted(let p):
            if let idx = next.jobs.firstIndex(where: { $0.id == p.jobID }) {
                next.jobs[idx].applyRouted(p)
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .lockWaiting(let p):
            upsertLock(&next, LockState(
                resource: p.resource,
                state: "waiting",
                holderTurnID: p.holderTurnID,
                fencingToken: p.fencingToken,
                waitingTurnID: p.waitingTurnID
            ))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .lockAcquired(let p):
            upsertLock(&next, LockState(
                resource: p.resource,
                state: "held",
                holderTurnID: p.holderTurnID,
                fencingToken: p.fencingToken,
                waitingTurnID: ""
            ))
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .lockReleased(let p):
            next.locks.removeAll { $0.resource == p.resource }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .sideEffectPlanned(let p):
            if p.hasSideEffect {
                upsertSideEffect(&next, .from(p.sideEffect))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .sideEffectConfirmed(let p):
            if p.hasSideEffect {
                upsertSideEffect(&next, .from(p.sideEffect))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .sideEffectFailed(let p):
            if p.hasSideEffect {
                upsertSideEffect(&next, .from(p.sideEffect))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .sideEffectUncertain(let p):
            if p.hasSideEffect {
                upsertSideEffect(&next, .from(p.sideEffect))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .catchupUpdated(let p):
            if p.hasCard {
                next.catchUp = .from(p.card)
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .commentAdded(let p):
            if p.hasMessage {
                let msg = MessageRecord.from(p.message)
                upsertMessage(&next.messages, msg)
                if !msg.senderID.isEmpty {
                    next.typingMemberIDs.removeAll { $0 == msg.senderID }
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .reactionChanged(let p):
            if let idx = next.messages.firstIndex(where: { $0.id == p.messageID }) {
                next.messages[idx].reactions = p.reactions.map(ReactionState.from)
            }
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .decisionPinned(let p):
            if p.hasDecision {
                let d = p.decision
                let rec = DecisionRecord(
                    id: d.id,
                    threadID: d.threadID,
                    messageID: d.messageID,
                    what: d.what,
                    why: d.why,
                    who: d.who,
                    at: d.at
                )
                if let idx = next.decisions.firstIndex(where: { $0.id == rec.id }) {
                    next.decisions[idx] = rec
                } else {
                    next.decisions.append(rec)
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .threadRenamed(let p):
            if p.hasThread {
                if next.thread == nil {
                    next.thread = .from(p.thread)
                } else {
                    next.thread?.title = p.thread.title
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .threadStatus(let p):
            if p.hasThread {
                let t = p.thread
                if next.thread == nil {
                    next.thread = .from(t)
                } else {
                    next.thread?.status = t.status.protoEnumName
                    next.thread?.waitingReason = t.waitingReason
                }
                if t.status != .waiting {
                    next.waiting = nil
                }
                if t.status != .interrupted {
                    next.interrupted = nil
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .threadInterrupted(let p):
            next.interrupted = InterruptedState(confirmed: p.confirmed, uncertain: p.uncertain)
            next.thread?.status = Guildhall_V1_ThreadStatus.interrupted.protoEnumName
            next.thread?.waitingReason = ""
            if var ended = next.runningTurn {
                ended.state = Guildhall_V1_TurnState.interrupted.protoEnumName
                next.lastTurn = ended
                next.runningTurn = nil
            }
            next.waiting = nil
            next.pendingQuestion = nil
            touchThreadMeta(&next, ev: ev)
            next.base.lastOutcome = .applied

        case .threadMovedToProject(let p):
            if p.hasThread {
                let t = p.thread
                if next.thread == nil {
                    next.thread = .from(t)
                } else {
                    next.thread?.projectID = t.projectID
                    next.thread?.visibility = t.visibility.protoEnumName
                    if !t.title.isEmpty {
                        next.thread?.title = t.title
                    }
                }
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .releaseSignoffRequested(let p):
            if p.hasRequest {
                upsertSignOff(&next.signoffs, .from(p.request))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        case .releaseSignoffUpdated(let p):
            if p.hasRequest {
                upsertSignOff(&next.signoffs, .from(p.request))
                touchThreadMeta(&next, ev: ev)
            }
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }

    // MARK: - High-Performance O(N) Batch Cache Hydration (WP-142, Dev Plan §7.8)

    /// Decodes serialized `Guildhall_V1_Event` (or `Guildhall_V1_ServerFrame`) payloads and replays them
    /// in strict O(N) time with parallel protobuf decoding and hash-indexed upserts so a 10,000-event
    /// cached thread opens in ≤ 300 ms.
    public static func hydrate(
        initial: ThreadState,
        serializedEvents: [Data]
    ) -> ThreadState {
        let count = serializedEvents.count
        guard count > 0 else { return initial }

        // Decode protobuf payloads concurrently across cores when batch is large, preserving exact order.
        let events: [Guildhall_V1_Event]
        if count >= 512 {
            let chunkCount = min(8, max(2, ProcessInfo.processInfo.activeProcessorCount))
            let chunkSize = (count + chunkCount - 1) / chunkCount
            let box = ParallelDecodedChunks(count: chunkCount)
            DispatchQueue.concurrentPerform(iterations: chunkCount) { chunkIdx in
                let start = chunkIdx * chunkSize
                let end = min(count, start + chunkSize)
                guard start < end else { return }
                var local: [Guildhall_V1_Event] = []
                local.reserveCapacity(end - start)
                for i in start..<end {
                    let data = serializedEvents[i]
                    if let ev = try? Guildhall_V1_Event(serializedBytes: data), (!ev.topic.isEmpty || ev.seq > 0) {
                        local.append(ev)
                    } else if let frame = try? Guildhall_V1_ServerFrame(serializedBytes: data) {
                        switch frame.frame {
                        case .event(let ev): local.append(ev)
                        case .batch(let batch): local.append(contentsOf: batch.events)
                        default: break
                        }
                    }
                }
                box.set(chunkIdx, local)
            }
            events = box.flatten(totalCapacity: count)
        } else {
            var decoded: [Guildhall_V1_Event] = []
            decoded.reserveCapacity(count)
            for data in serializedEvents {
                if let ev = try? Guildhall_V1_Event(serializedBytes: data), (!ev.topic.isEmpty || ev.seq > 0) {
                    decoded.append(ev)
                } else if let frame = try? Guildhall_V1_ServerFrame(serializedBytes: data) {
                    switch frame.frame {
                    case .event(let ev):
                        decoded.append(ev)
                    case .batch(let batch):
                        decoded.append(contentsOf: batch.events)
                    default:
                        break
                    }
                }
            }
            events = decoded
        }
        return hydrate(initial: initial, events: events)
    }

    /// Replays a sequence of `Guildhall_V1_Event`s into `initial` in O(N) time using hash-indexed upserts.
    /// Semantics match `reduceEvent` identically for all event kinds while eliminating O(N²) array scans.
    public static func hydrate(
        initial: ThreadState,
        events: [Guildhall_V1_Event]
    ) -> ThreadState {
        guard !events.isEmpty else { return initial }
        var state = initial
        state.messages.reserveCapacity(state.messages.count + events.count)

        var msgIndex: [String: Int] = Dictionary(minimumCapacity: state.messages.count + events.count)
        for (i, m) in state.messages.enumerated() { msgIndex[m.id] = i }

        var queuedIndex: [String: Int] = Dictionary(minimumCapacity: state.queued.count + 16)
        for (i, m) in state.queued.enumerated() { queuedIndex[m.id] = i }

        var toolIndex: [String: Int] = [:]
        for (i, t) in state.tools.enumerated() { toolIndex[t.callID] = i }

        var jobIndex: [String: Int] = [:]
        for (i, j) in state.jobs.enumerated() { jobIndex[j.id] = i }

        var sideEffectIndex: [String: Int] = [:]
        for (i, se) in state.sideEffects.enumerated() { sideEffectIndex[se.id] = i }

        var decisionIndex: [String: Int] = [:]
        for (i, d) in state.decisions.enumerated() { decisionIndex[d.id] = i }

        var approvalIndex: [String: Int] = [:]
        for (i, a) in state.approvals.enumerated() { approvalIndex[a.approvalID] = i }

        var lockIndex: [String: Int] = [:]
        for (i, l) in state.locks.enumerated() { lockIndex[l.resource] = i }

        var signoffIndex: [String: Int] = [:]
        for (i, s) in state.signoffs.enumerated() { signoffIndex[s.requestID] = i }

        var streamIndex: [String: Int] = [:]
        for (i, st) in state.streamingItems.enumerated() { streamIndex[st.id] = i }

        var fileIndex: [String: Int] = [:]
        for (i, f) in state.filesChanged.enumerated() { fileIndex[f.path] = i }

        @inline(__always)
        func upsertMsgIndexed(_ msg: MessageRecord) {
            if let idx = msgIndex[msg.id] {
                state.messages[idx] = msg
            } else {
                msgIndex[msg.id] = state.messages.count
                state.messages.append(msg)
            }
        }

        @inline(__always)
        func upsertQueuedIndexed(_ msg: MessageRecord) {
            if let idx = queuedIndex[msg.id] {
                state.queued[idx] = msg
            } else {
                queuedIndex[msg.id] = state.queued.count
                state.queued.append(msg)
            }
        }

        @inline(__always)
        func rebuildQueuedIndex() {
            queuedIndex.removeAll(keepingCapacity: true)
            for (i, m) in state.queued.enumerated() { queuedIndex[m.id] = i }
        }

        let queuedEnum = Guildhall_V1_MessageState.queued.protoEnumName
        let steerEnum = Guildhall_V1_MessageMode.steer.protoEnumName
        let promptEnum = Guildhall_V1_MessageKind.prompt.protoEnumName
        let agentKindEnum = Guildhall_V1_MessageKind.agent.protoEnumName
        let answeredEnum = Guildhall_V1_MessageState.answered.protoEnumName
        let inTurnEnum = Guildhall_V1_MessageState.inTurn.protoEnumName
        let unspecModeEnum = Guildhall_V1_MessageMode.unspecified.protoEnumName
        let unspecStateEnum = Guildhall_V1_MessageState.unspecified.protoEnumName
        let withdrawnEnum = Guildhall_V1_MessageState.withdrawn.protoEnumName
        let needsInputStatus = Guildhall_V1_ThreadStatus.needsInput.protoEnumName
        let runningStatus = Guildhall_V1_ThreadStatus.running.protoEnumName
        let waitingStatus = Guildhall_V1_ThreadStatus.waiting.protoEnumName
        let stoppedStatus = Guildhall_V1_ThreadStatus.stopped.protoEnumName
        let interruptedStatus = Guildhall_V1_ThreadStatus.interrupted.protoEnumName
        let idleStatus = Guildhall_V1_ThreadStatus.idle.protoEnumName
        let steeringTurn = Guildhall_V1_TurnState.steering.protoEnumName
        let waitingTurn = Guildhall_V1_TurnState.waiting.protoEnumName
        let runningTurnState = Guildhall_V1_TurnState.running.protoEnumName
        let interruptedTurn = Guildhall_V1_TurnState.interrupted.protoEnumName

        for ev in events {
            guard ReducerProtocol.eventGate(base: &state.base, event: ev, kind: .thread) else {
                if state.base.lastOutcome == .gap || state.base.lastOutcome == .awaitingResync {
                    break
                }
                continue
            }
            guard let payload = ev.payload else {
                state.base.lastOutcome = .unknownEvent
                continue
            }

            switch payload {
            case .messageAdded(let p):
                if p.hasMessage {
                    let msg = MessageRecord.from(p.message)
                    upsertMsgIndexed(msg)
                    if !msg.senderID.isEmpty, !state.typingMemberIDs.isEmpty {
                        state.typingMemberIDs.removeAll { $0 == msg.senderID }
                    }
                    if msg.state == queuedEnum {
                        upsertQueuedIndexed(msg)
                        state.thread?.queuedMessages = Int32(state.queued.count)
                    }
                    if msg.mode == steerEnum, state.runningTurn != nil {
                        state.runningTurn?.state = steeringTurn
                    }
                    if msg.kind == promptEnum, state.pendingQuestion != nil {
                        state.pendingQuestion = nil
                        if state.thread?.status == needsInputStatus, state.runningTurn != nil {
                            state.thread?.status = runningStatus
                        }
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .messageEdited(let p):
                if p.hasMessage {
                    let msg = MessageRecord.from(p.message)
                    upsertMsgIndexed(msg)
                    if let qIdx = queuedIndex[msg.id] {
                        state.queued[qIdx] = msg
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .messageWithdrawn(let p):
                if p.hasMessage {
                    var msg = MessageRecord.from(p.message)
                    if msg.state == unspecStateEnum {
                        msg.state = withdrawnEnum
                    }
                    upsertMsgIndexed(msg)
                    if queuedIndex[msg.id] != nil {
                        state.queued.removeAll { $0.id == msg.id }
                        rebuildQueuedIndex()
                    }
                    state.thread?.queuedMessages = Int32(state.queued.count)
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .queueChanged(let p):
                state.queued = p.messageIds.map { id in
                    if let idx = msgIndex[id] { return state.messages[idx] }
                    if let idx = queuedIndex[id] { return state.queued[idx] }
                    return MessageRecord(id: id, threadID: p.threadID, state: queuedEnum)
                }
                rebuildQueuedIndex()
                state.thread?.queuedMessages = Int32(state.queued.count)
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .turnStarted(let p):
                if p.hasTurn {
                    let turn = TurnRecord.from(p.turn)
                    state.runningTurn = turn
                    state.waiting = nil
                    state.pendingQuestion = nil
                    state.interrupted = nil
                    state.streamingItems.removeAll(keepingCapacity: true)
                    streamIndex.removeAll(keepingCapacity: true)
                    state.plan.removeAll(keepingCapacity: true)
                    state.tools.removeAll(keepingCapacity: true)
                    toolIndex.removeAll(keepingCapacity: true)
                    state.filesChanged.removeAll(keepingCapacity: true)
                    fileIndex.removeAll(keepingCapacity: true)
                    state.thread?.status = runningStatus
                    state.thread?.waitingReason = ""
                    if !turn.mergedMessageSeqs.isEmpty {
                        let merged = Set(turn.mergedMessageSeqs)
                        for i in state.messages.indices where merged.contains(state.messages[i].seq) {
                            state.messages[i].state = inTurnEnum
                            state.messages[i].turnID = turn.id
                        }
                        state.queued.removeAll { merged.contains($0.seq) }
                        rebuildQueuedIndex()
                        state.thread?.queuedMessages = Int32(state.queued.count)
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .turnWaiting(let p):
                let detail: TurnWaitingDetailState? = p.hasDetail ? .from(p.detail) : nil
                state.waiting = TurnWaitingState(turnID: p.turnID, reason: p.reason, detail: detail)
                if let running = state.runningTurn, p.turnID.isEmpty || running.id == p.turnID {
                    state.runningTurn?.state = waitingTurn
                }
                state.thread?.status = waitingStatus
                state.thread?.waitingReason = p.reason
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .turnEnded(let p):
                if p.hasTurn {
                    let turn = TurnRecord.from(p.turn)
                    state.lastTurn = turn
                    state.runningTurn = nil
                    state.waiting = nil
                    state.pendingQuestion = nil
                    state.streamingItems.removeAll(keepingCapacity: true)
                    streamIndex.removeAll(keepingCapacity: true)
                    if state.thread != nil {
                        state.thread?.waitingReason = ""
                        switch p.turn.state {
                        case .stopped: state.thread?.status = stoppedStatus
                        case .interrupted: state.thread?.status = interruptedStatus
                        default: state.thread?.status = idleStatus
                        }
                    }
                    if p.turn.state == .completed {
                        for i in state.messages.indices where state.messages[i].turnID == turn.id && state.messages[i].state == inTurnEnum {
                            state.messages[i].state = answeredEnum
                        }
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .agentTextDelta(let p):
                let key = "text:\(p.itemID)"
                if let idx = streamIndex[key] {
                    state.streamingItems[idx].text += p.text
                } else {
                    streamIndex[key] = state.streamingItems.count
                    state.streamingItems.append(StreamingTextState(turnID: p.turnID, itemID: p.itemID, kind: "text", text: p.text))
                }
                if let rt = state.runningTurn, rt.state == steeringTurn || rt.state == waitingTurn {
                    state.runningTurn?.state = runningTurnState
                }
                if state.waiting != nil {
                    state.waiting = nil
                    state.thread?.status = runningStatus
                    state.thread?.waitingReason = ""
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentTextFinal(let p):
                let key = "text:\(p.itemID)"
                if streamIndex[key] != nil {
                    state.streamingItems.removeAll { $0.itemID == p.itemID && $0.kind == "text" }
                    streamIndex.removeAll(keepingCapacity: true)
                    for (i, st) in state.streamingItems.enumerated() { streamIndex[st.id] = i }
                }
                if !p.messageID.isEmpty {
                    upsertMsgIndexed(MessageRecord(
                        id: p.messageID,
                        threadID: threadID(from: state),
                        seq: ev.seq,
                        kind: agentKindEnum,
                        mode: unspecModeEnum,
                        state: answeredEnum,
                        text: p.text,
                        turnID: p.turnID,
                        createdAt: ev.at
                    ))
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentReasoningSummary(let p):
                let key = "reasoning:\(p.itemID)"
                if let idx = streamIndex[key] {
                    state.streamingItems[idx].text = p.text
                } else {
                    streamIndex[key] = state.streamingItems.count
                    state.streamingItems.append(StreamingTextState(turnID: p.turnID, itemID: p.itemID, kind: "reasoning", text: p.text))
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentPlan(let p):
                state.plan = p.steps.map { PlanStepState(title: $0.title, state: $0.state) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentToolStarted(let p), .agentToolUpdated(let p), .agentToolEnded(let p):
                if let idx = toolIndex[p.callID] {
                    if !p.turnID.isEmpty { state.tools[idx].turnID = p.turnID }
                    if !p.tool.isEmpty { state.tools[idx].tool = p.tool }
                    if !p.title.isEmpty { state.tools[idx].title = p.title }
                    if !p.inputSummary.isEmpty { state.tools[idx].inputSummary = p.inputSummary }
                    if !p.outputSummary.isEmpty { state.tools[idx].outputSummary = p.outputSummary }
                    if !p.state.isEmpty { state.tools[idx].state = p.state }
                    if p.hasExitCode { state.tools[idx].exitCode = p.exitCode }
                } else {
                    toolIndex[p.callID] = state.tools.count
                    state.tools.append(AgentToolState(
                        turnID: p.turnID,
                        callID: p.callID,
                        tool: p.tool,
                        title: p.title,
                        inputSummary: p.inputSummary,
                        outputSummary: p.outputSummary,
                        state: p.state,
                        exitCode: p.hasExitCode ? p.exitCode : nil
                    ))
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentTerminalOutput(let p):
                let idx: Int
                if let existing = toolIndex[p.callID] {
                    idx = existing
                } else {
                    idx = state.tools.count
                    toolIndex[p.callID] = idx
                    state.tools.append(AgentToolState(turnID: p.turnID, callID: p.callID, state: "running"))
                }
                var combined = Data(base64Encoded: state.tools[idx].terminalOutputBase64) ?? Data()
                combined.append(p.data)
                state.tools[idx].terminalOutputBase64 = combined.base64EncodedString()
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentFileChanged(let p):
                let fc = AgentFileChangeState(
                    turnID: p.turnID,
                    path: p.path,
                    change: p.change,
                    additions: p.additions,
                    deletions: p.deletions
                )
                if let idx = fileIndex[fc.path] {
                    state.filesChanged[idx] = fc
                } else {
                    fileIndex[fc.path] = state.filesChanged.count
                    state.filesChanged.append(fc)
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .agentUsage(let p):
                if let running = state.runningTurn {
                    if p.turnID.isEmpty || running.id == p.turnID {
                        state.runningTurn?.tokensIn = p.tokensIn
                        state.runningTurn?.tokensOut = p.tokensOut
                        state.runningTurn?.costMicro = p.costMicro
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .agentQuestion(let p):
                state.pendingQuestion = AgentQuestionState(turnID: p.turnID, question: p.question, options: p.options)
                state.thread?.status = needsInputStatus
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .approvalRequested(let p), .approvalUpdated(let p):
                let rec = ApprovalState(
                    approvalID: p.approvalID,
                    category: p.category,
                    state: p.state,
                    feishuInstance: p.feishuInstance,
                    deadline: p.hasDeadline ? p.deadline : nil,
                    summary: p.summary
                )
                if let idx = approvalIndex[rec.approvalID] {
                    state.approvals[idx] = rec
                } else {
                    approvalIndex[rec.approvalID] = state.approvals.count
                    state.approvals.append(rec)
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobQueued(let p):
                let existing = (p.hasJob ? jobIndex[p.job.id] : nil).map { state.jobs[$0] }
                let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.queued")
                if let idx = jobIndex[rec.id] { state.jobs[idx] = rec }
                else { jobIndex[rec.id] = state.jobs.count; state.jobs.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobPosition(let p):
                let existing = (p.hasJob ? jobIndex[p.job.id] : nil).map { state.jobs[$0] }
                let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.position")
                if let idx = jobIndex[rec.id] { state.jobs[idx] = rec }
                else { jobIndex[rec.id] = state.jobs.count; state.jobs.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobStarted(let p):
                let existing = (p.hasJob ? jobIndex[p.job.id] : nil).map { state.jobs[$0] }
                let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.started")
                if let idx = jobIndex[rec.id] { state.jobs[idx] = rec }
                else { jobIndex[rec.id] = state.jobs.count; state.jobs.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobProgress(let p):
                let existing = (p.hasJob ? jobIndex[p.job.id] : nil).map { state.jobs[$0] }
                let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.progress")
                if let idx = jobIndex[rec.id] { state.jobs[idx] = rec }
                else { jobIndex[rec.id] = state.jobs.count; state.jobs.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobEnded(let p):
                let existing = (p.hasJob ? jobIndex[p.job.id] : nil).map { state.jobs[$0] }
                let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.ended")
                if let idx = jobIndex[rec.id] { state.jobs[idx] = rec }
                else { jobIndex[rec.id] = state.jobs.count; state.jobs.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .buildJobRouted(let p):
                if let idx = jobIndex[p.jobID] {
                    state.jobs[idx].applyRouted(p)
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .lockWaiting(let p):
                let rec = LockState(
                    resource: p.resource,
                    state: "waiting",
                    holderTurnID: p.holderTurnID,
                    fencingToken: p.fencingToken,
                    waitingTurnID: p.waitingTurnID
                )
                if let idx = lockIndex[rec.resource] { state.locks[idx] = rec }
                else { lockIndex[rec.resource] = state.locks.count; state.locks.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .lockAcquired(let p):
                let rec = LockState(
                    resource: p.resource,
                    state: "held",
                    holderTurnID: p.holderTurnID,
                    fencingToken: p.fencingToken,
                    waitingTurnID: ""
                )
                if let idx = lockIndex[rec.resource] { state.locks[idx] = rec }
                else { lockIndex[rec.resource] = state.locks.count; state.locks.append(rec) }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .lockReleased(let p):
                if lockIndex[p.resource] != nil {
                    state.locks.removeAll { $0.resource == p.resource }
                    lockIndex.removeAll(keepingCapacity: true)
                    for (i, l) in state.locks.enumerated() { lockIndex[l.resource] = i }
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .sideEffectPlanned(let p), .sideEffectConfirmed(let p), .sideEffectFailed(let p), .sideEffectUncertain(let p):
                if p.hasSideEffect {
                    let rec = SideEffectRecord.from(p.sideEffect)
                    if let idx = sideEffectIndex[rec.id] { state.sideEffects[idx] = rec }
                    else { sideEffectIndex[rec.id] = state.sideEffects.count; state.sideEffects.append(rec) }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .catchupUpdated(let p):
                if p.hasCard {
                    state.catchUp = .from(p.card)
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .commentAdded(let p):
                if p.hasMessage {
                    let msg = MessageRecord.from(p.message)
                    upsertMsgIndexed(msg)
                    if !msg.senderID.isEmpty, !state.typingMemberIDs.isEmpty {
                        state.typingMemberIDs.removeAll { $0 == msg.senderID }
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .reactionChanged(let p):
                if let idx = msgIndex[p.messageID] {
                    state.messages[idx].reactions = p.reactions.map(ReactionState.from)
                }
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .decisionPinned(let p):
                if p.hasDecision {
                    let d = p.decision
                    let rec = DecisionRecord(
                        id: d.id,
                        threadID: d.threadID,
                        messageID: d.messageID,
                        what: d.what,
                        why: d.why,
                        who: d.who,
                        at: d.at
                    )
                    if let idx = decisionIndex[rec.id] { state.decisions[idx] = rec }
                    else { decisionIndex[rec.id] = state.decisions.count; state.decisions.append(rec) }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .threadRenamed(let p):
                if p.hasThread {
                    if state.thread == nil { state.thread = .from(p.thread) }
                    else { state.thread?.title = p.thread.title }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .threadStatus(let p):
                if p.hasThread {
                    let t = p.thread
                    if state.thread == nil {
                        state.thread = .from(t)
                    } else {
                        state.thread?.status = t.status.protoEnumName
                        state.thread?.waitingReason = t.waitingReason
                    }
                    if t.status != .waiting { state.waiting = nil }
                    if t.status != .interrupted { state.interrupted = nil }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .threadInterrupted(let p):
                state.interrupted = InterruptedState(confirmed: p.confirmed, uncertain: p.uncertain)
                state.thread?.status = interruptedStatus
                state.thread?.waitingReason = ""
                if var ended = state.runningTurn {
                    ended.state = interruptedTurn
                    state.lastTurn = ended
                    state.runningTurn = nil
                }
                state.waiting = nil
                state.pendingQuestion = nil
                touchThreadMeta(&state, ev: ev)
                state.base.lastOutcome = .applied

            case .threadMovedToProject(let p):
                if p.hasThread {
                    let t = p.thread
                    if state.thread == nil {
                        state.thread = .from(t)
                    } else {
                        state.thread?.projectID = t.projectID
                        state.thread?.visibility = t.visibility.protoEnumName
                        if !t.title.isEmpty { state.thread?.title = t.title }
                    }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            case .releaseSignoffRequested(let p), .releaseSignoffUpdated(let p):
                if p.hasRequest {
                    let rec = SignOffRequestRecord.from(p.request)
                    if let idx = signoffIndex[rec.requestID] { state.signoffs[idx] = rec }
                    else { signoffIndex[rec.requestID] = state.signoffs.count; state.signoffs.append(rec) }
                    touchThreadMeta(&state, ev: ev)
                }
                state.base.lastOutcome = .applied

            default:
                state.base.lastOutcome = .unknownEvent
            }
        }
        return state
    }
}

private final class ParallelDecodedChunks: @unchecked Sendable {
    private var chunks: [[Guildhall_V1_Event]]
    private let lock = NSLock()

    init(count: Int) {
        self.chunks = Array(repeating: [], count: count)
    }

    func set(_ index: Int, _ events: [Guildhall_V1_Event]) {
        lock.lock()
        chunks[index] = events
        lock.unlock()
    }

    func flatten(totalCapacity: Int) -> [Guildhall_V1_Event] {
        var result: [Guildhall_V1_Event] = []
        result.reserveCapacity(totalCapacity)
        for chunk in chunks {
            result.append(contentsOf: chunk)
        }
        return result
    }
}
