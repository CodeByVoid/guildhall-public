package com.guildhall.core.data.reducers

import com.guildhall.core.model.*
import com.guildhall.v1.*
import java.util.Base64

/**
 * Pure immutable reducer for `thread:<id>` matching `backend/internal/stream/reducers/thread.go`.
 */
object ThreadReducer {
    fun initial(topic: String): ThreadState = ThreadState(topic = topic)

    fun reduce(prev: ThreadState, frame: ServerFrame?): ThreadState {
        if (frame == null) return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        return when (frame.frameCase) {
            ServerFrame.FrameCase.SNAPSHOT -> reduceSnapshot(prev, frame.snapshot)
            ServerFrame.FrameCase.EVENT -> reduceEvent(prev, frame.event)
            ServerFrame.FrameCase.BATCH -> {
                if (!frame.hasBatch() || frame.batch.eventsCount == 0) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    ReducerProtocol.reduceBatch(prev, frame.batch, ::reduceEvent)
                }
            }
            ServerFrame.FrameCase.RESYNC -> {
                val base = ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.THREAD)
                prev.withBase(base)
            }
            ServerFrame.FrameCase.PRESENCE_UPDATE -> reducePresence(prev, frame.presenceUpdate)
            ServerFrame.FrameCase.TYPING_UPDATE -> reduceTyping(prev, frame.typingUpdate)
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun ThreadState.withBase(b: BaseState): ThreadState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun threadIdOf(s: ThreadState): String =
        s.thread?.id?.takeIf { it.isNotEmpty() } ?: s.topic.removePrefix("thread:")

    private fun reduceSnapshot(prev: ThreadState, snap: Snapshot): ThreadState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.THREAD)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.THREAD || !snap.hasThread()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.thread
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        return ThreadState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            thread = if (data.hasThread()) ProtoMappers.thread(data.thread) else null,
            messages = data.messagesList.map(ProtoMappers::message),
            runningTurn = if (data.hasRunningTurn()) ProtoMappers.turn(data.runningTurn) else null,
            queued = data.queuedList.map(ProtoMappers::message),
            catchUp = if (data.hasCatchUp()) {
                val cu = data.catchUp
                CatchUpCardState(
                    threadId = cu.threadId,
                    text = cu.text,
                    updatedAt = cu.updatedAt,
                    updatedBy = cu.updatedBy,
                    version = cu.version,
                    coversUpToSeq = cu.coversUpToSeq,
                )
            } else null,
            sideEffects = data.openSideEffectsList.map(ProtoMappers::sideEffect),
            jobs = data.jobsList.map(ProtoMappers::buildJob),
            signoffs = data.signoffsList.map(ProtoMappers::signOff),
        )
    }

    private fun reducePresence(prev: ThreadState, p: PresenceUpdate): ThreadState {
        val tid = threadIdOf(prev)
        if (p.threadId.isEmpty() || (tid.isNotEmpty() && p.threadId != tid)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        val pres = p.membersList
            .map { MemberPresenceState(memberId = it.memberId, state = it.state.name) }
            .sortedBy { it.memberId }
        return prev.copy(presence = pres, lastOutcome = ReduceOutcome.EPHEMERAL)
    }

    private fun reduceTyping(prev: ThreadState, t: TypingUpdate): ThreadState {
        val tid = threadIdOf(prev)
        if (t.threadId.isEmpty() || (tid.isNotEmpty() && t.threadId != tid)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        val mid = t.memberId
        val nextTyping = if (mid.isNotEmpty() && !prev.typingMemberIds.contains(mid)) {
            (prev.typingMemberIds + mid).sorted()
        } else {
            prev.typingMemberIds
        }
        return prev.copy(typingMemberIds = nextTyping, lastOutcome = ReduceOutcome.EPHEMERAL)
    }

    private fun ThreadState.touchMeta(ev: Event): ThreadState {
        val t = thread ?: return this
        return copy(
            thread = t.copy(
                lastSeq = ev.seq,
                updatedAt = if (ev.at > 0L) ev.at else t.updatedAt,
            ),
        )
    }

    private fun reduceEvent(prev: ThreadState, ev: Event): ThreadState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.THREAD)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.MESSAGE_ADDED -> {
                val p = ev.messageAdded
                if (p.hasMessage()) {
                    val msg = ProtoMappers.message(p.message)
                    var messages = upsertMessage(next.messages, msg)
                    val typing = next.typingMemberIds.filterNot { it == msg.senderId }
                    var queued = next.queued
                    var thread = next.thread
                    if (msg.state == MessageState.MESSAGE_STATE_QUEUED.name) {
                        queued = upsertMessage(queued, msg)
                        if (thread != null) thread = thread.copy(queuedMessages = queued.size)
                    }
                    var runningTurn = next.runningTurn
                    if (msg.mode == MessageMode.MESSAGE_MODE_STEER.name && runningTurn != null) {
                        runningTurn = runningTurn.copy(state = TurnState.TURN_STATE_STEERING.name)
                    }
                    var pendingQ = next.pendingQuestion
                    if (msg.kind == MessageKind.MESSAGE_KIND_PROMPT.name && pendingQ != null) {
                        pendingQ = null
                        if (thread != null && thread.status == ThreadStatus.THREAD_STATUS_NEEDS_INPUT.name && runningTurn != null) {
                            thread = thread.copy(status = ThreadStatus.THREAD_STATUS_RUNNING.name)
                        }
                    }
                    next = next.copy(
                        messages = messages,
                        typingMemberIds = typing,
                        queued = queued,
                        thread = thread,
                        runningTurn = runningTurn,
                        pendingQuestion = pendingQ,
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.MESSAGE_EDITED -> {
                val p = ev.messageEdited
                if (p.hasMessage()) {
                    val msg = ProtoMappers.message(p.message)
                    val messages = upsertMessage(next.messages, msg)
                    val queued = next.queued.map { if (it.id == msg.id) msg else it }
                    next = next.copy(messages = messages, queued = queued).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.MESSAGE_WITHDRAWN -> {
                val p = ev.messageWithdrawn
                if (p.hasMessage()) {
                    var msg = ProtoMappers.message(p.message)
                    if (msg.state == MessageState.MESSAGE_STATE_UNSPECIFIED.name) {
                        msg = msg.copy(state = MessageState.MESSAGE_STATE_WITHDRAWN.name)
                    }
                    val messages = upsertMessage(next.messages, msg)
                    val queued = next.queued.filterNot { it.id == msg.id }
                    val thread = next.thread?.copy(queuedMessages = queued.size)
                    next = next.copy(messages = messages, queued = queued, thread = thread).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.QUEUE_CHANGED -> {
                val p = ev.queueChanged
                val byId = LinkedHashMap<String, MessageRecord>()
                next.messages.forEach { byId[it.id] = it }
                next.queued.forEach { byId[it.id] = it }
                val rebuilt = p.messageIdsList.map { id ->
                    byId[id] ?: MessageRecord(
                        id = id,
                        threadId = p.threadId,
                        state = MessageState.MESSAGE_STATE_QUEUED.name,
                    )
                }
                val thread = next.thread?.copy(queuedMessages = rebuilt.size)
                next = next.copy(queued = rebuilt, thread = thread)
                    .touchMeta(ev)
                    .copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.TURN_STARTED -> {
                val p = ev.turnStarted
                if (p.hasTurn()) {
                    val turn = ProtoMappers.turn(p.turn)!!
                    var thread = next.thread?.copy(
                        status = ThreadStatus.THREAD_STATUS_RUNNING.name,
                        waitingReason = "",
                    )
                    var messages = next.messages
                    var queued = next.queued
                    if (turn.mergedMessageSeqs.isNotEmpty()) {
                        val merged = turn.mergedMessageSeqs.toHashSet()
                        messages = messages.map { m ->
                            if (merged.contains(m.seq)) {
                                m.copy(state = MessageState.MESSAGE_STATE_IN_TURN.name, turnId = turn.id)
                            } else m
                        }
                        queued = queued.filterNot { merged.contains(it.seq) }
                        if (thread != null) thread = thread.copy(queuedMessages = queued.size)
                    }
                    next = next.copy(
                        runningTurn = turn,
                        waiting = null,
                        pendingQuestion = null,
                        interrupted = null,
                        streamingItems = emptyList(),
                        plan = emptyList(),
                        tools = emptyList(),
                        filesChanged = emptyList(),
                        thread = thread,
                        messages = messages,
                        queued = queued,
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.TURN_WAITING -> {
                val p = ev.turnWaiting
                val detail = if (p.hasDetail()) {
                    val d = p.detail
                    TurnWaitingDetailState(
                        windowEndAt = if (d.hasWindowEndAt()) d.windowEndAt else null,
                        windowStartAt = if (d.hasWindowStartAt()) d.windowStartAt else null,
                        etaAt = if (d.hasEtaAt()) d.etaAt else null,
                        expectedDurationS = if (d.hasExpectedDurationS()) d.expectedDurationS else null,
                        nAhead = if (d.hasNAhead()) d.nAhead else null,
                        startedByName = d.startedByName,
                        actionKey = d.actionKey,
                        lockResource = d.lockResource,
                        jobId = d.jobId,
                    )
                } else null
                val runningTurn = next.runningTurn?.let { rt ->
                    if (p.turnId.isEmpty() || rt.id == p.turnId) {
                        rt.copy(state = TurnState.TURN_STATE_WAITING.name)
                    } else rt
                }
                val thread = next.thread?.copy(
                    status = ThreadStatus.THREAD_STATUS_WAITING.name,
                    waitingReason = p.reason,
                )
                next = next.copy(
                    waiting = TurnWaitingState(turnId = p.turnId, reason = p.reason, detail = detail),
                    runningTurn = runningTurn,
                    thread = thread,
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.TURN_ENDED -> {
                val p = ev.turnEnded
                if (p.hasTurn()) {
                    val turn = ProtoMappers.turn(p.turn)!!
                    val thread = next.thread?.copy(
                        waitingReason = "",
                        status = when (p.turn.state) {
                            TurnState.TURN_STATE_STOPPED -> ThreadStatus.THREAD_STATUS_STOPPED.name
                            TurnState.TURN_STATE_INTERRUPTED -> ThreadStatus.THREAD_STATUS_INTERRUPTED.name
                            else -> ThreadStatus.THREAD_STATUS_IDLE.name
                        },
                    )
                    val messages = if (p.turn.state == TurnState.TURN_STATE_COMPLETED) {
                        next.messages.map { m ->
                            if (m.turnId == turn.id && m.state == MessageState.MESSAGE_STATE_IN_TURN.name) {
                                m.copy(state = MessageState.MESSAGE_STATE_ANSWERED.name)
                            } else m
                        }
                    } else next.messages
                    next = next.copy(
                        lastTurn = turn,
                        runningTurn = null,
                        waiting = null,
                        pendingQuestion = null,
                        streamingItems = emptyList(),
                        thread = thread,
                        messages = messages,
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TEXT_DELTA -> {
                val p = ev.agentTextDelta
                val idx = next.streamingItems.indexOfFirst { it.itemId == p.itemId && it.kind == "text" }
                val items = if (idx >= 0) {
                    next.streamingItems.toMutableList().apply {
                        this[idx] = this[idx].copy(text = this[idx].text + p.text)
                    }
                } else {
                    next.streamingItems + StreamingTextState(
                        turnId = p.turnId,
                        itemId = p.itemId,
                        kind = "text",
                        text = p.text,
                    )
                }
                val runningTurn = next.runningTurn?.let { rt ->
                    if (rt.state == TurnState.TURN_STATE_STEERING.name || rt.state == TurnState.TURN_STATE_WAITING.name) {
                        rt.copy(state = TurnState.TURN_STATE_RUNNING.name)
                    } else rt
                }
                val thread = if (next.waiting != null) {
                    next.thread?.copy(status = ThreadStatus.THREAD_STATUS_RUNNING.name, waitingReason = "")
                } else next.thread
                next = next.copy(
                    streamingItems = items,
                    runningTurn = runningTurn,
                    waiting = null,
                    thread = thread,
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TEXT_FINAL -> {
                val p = ev.agentTextFinal
                val items = next.streamingItems.filterNot { it.itemId == p.itemId && it.kind == "text" }
                val messages = if (p.messageId.isNotEmpty()) {
                    upsertMessage(
                        next.messages,
                        MessageRecord(
                            id = p.messageId,
                            threadId = threadIdOf(next),
                            seq = ev.seq,
                            kind = MessageKind.MESSAGE_KIND_AGENT.name,
                            mode = MessageMode.MESSAGE_MODE_UNSPECIFIED.name,
                            state = MessageState.MESSAGE_STATE_ANSWERED.name,
                            text = p.text,
                            turnId = p.turnId,
                            createdAt = ev.at,
                        ),
                    )
                } else next.messages
                next = next.copy(streamingItems = items, messages = messages)
                    .touchMeta(ev)
                    .copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_REASONING_SUMMARY -> {
                val p = ev.agentReasoningSummary
                val idx = next.streamingItems.indexOfFirst { it.itemId == p.itemId && it.kind == "reasoning" }
                val items = if (idx >= 0) {
                    next.streamingItems.toMutableList().apply {
                        this[idx] = this[idx].copy(text = p.text)
                    }
                } else {
                    next.streamingItems + StreamingTextState(
                        turnId = p.turnId,
                        itemId = p.itemId,
                        kind = "reasoning",
                        text = p.text,
                    )
                }
                next = next.copy(streamingItems = items)
                    .touchMeta(ev)
                    .copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_PLAN -> {
                val steps = ev.agentPlan.stepsList.map { PlanStepState(it.title, it.state) }
                next = next.copy(plan = steps).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TOOL_STARTED -> {
                next = next.copy(tools = upsertTool(next.tools, ev.agentToolStarted))
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TOOL_UPDATED -> {
                next = next.copy(tools = upsertTool(next.tools, ev.agentToolUpdated))
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TOOL_ENDED -> {
                next = next.copy(tools = upsertTool(next.tools, ev.agentToolEnded))
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_TERMINAL_OUTPUT -> {
                val p = ev.agentTerminalOutput
                val tools = next.tools.toMutableList()
                val idx = tools.indexOfFirst { it.callId == p.callId }.let { existing ->
                    if (existing >= 0) existing else {
                        tools.add(AgentToolState(turnId = p.turnId, callId = p.callId, state = "running"))
                        tools.lastIndex
                    }
                }
                val prevBytes = if (tools[idx].terminalOutputBase64.isEmpty()) {
                    ByteArray(0)
                } else {
                    Base64.getDecoder().decode(tools[idx].terminalOutputBase64)
                }
                val combined = prevBytes + p.data.toByteArray()
                tools[idx] = tools[idx].copy(
                    terminalOutputBase64 = Base64.getEncoder().encodeToString(combined),
                )
                next = next.copy(tools = tools).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_FILE_CHANGED -> {
                val p = ev.agentFileChanged
                val fc = AgentFileChangeState(
                    turnId = p.turnId,
                    path = p.path,
                    change = p.change,
                    additions = p.additions,
                    deletions = p.deletions,
                )
                val idx = next.filesChanged.indexOfFirst { it.path == fc.path }
                val files = if (idx >= 0) {
                    next.filesChanged.toMutableList().apply { this[idx] = fc }
                } else {
                    next.filesChanged + fc
                }
                next = next.copy(filesChanged = files).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_USAGE -> {
                val p = ev.agentUsage
                val rt = next.runningTurn
                if (rt != null) {
                    val updatedTurn = if (p.turnId.isEmpty() || rt.id == p.turnId) {
                        rt.copy(tokensIn = p.tokensIn, tokensOut = p.tokensOut, costMicro = p.costMicro)
                    } else rt
                    next = next.copy(runningTurn = updatedTurn).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.AGENT_QUESTION -> {
                val p = ev.agentQuestion
                next = next.copy(
                    pendingQuestion = AgentQuestionState(
                        turnId = p.turnId,
                        question = p.question,
                        options = p.optionsList.toList(),
                    ),
                    thread = next.thread?.copy(status = ThreadStatus.THREAD_STATUS_NEEDS_INPUT.name),
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.APPROVAL_REQUESTED -> {
                next = next.copy(approvals = upsertApproval(next.approvals, ev.approvalRequested))
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.APPROVAL_UPDATED -> {
                next = next.copy(approvals = upsertApproval(next.approvals, ev.approvalUpdated))
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.BUILD_JOB_QUEUED -> {
                next = applyJobEvent(next, ev, ev.buildJobQueued, "build.job.queued")
            }

            Event.PayloadCase.BUILD_JOB_POSITION -> {
                next = applyJobEvent(next, ev, ev.buildJobPosition, "build.job.position")
            }

            Event.PayloadCase.BUILD_JOB_STARTED -> {
                next = applyJobEvent(next, ev, ev.buildJobStarted, "build.job.started")
            }

            Event.PayloadCase.BUILD_JOB_PROGRESS -> {
                next = applyJobEvent(next, ev, ev.buildJobProgress, "build.job.progress")
            }

            Event.PayloadCase.BUILD_JOB_ENDED -> {
                next = applyJobEvent(next, ev, ev.buildJobEnded, "build.job.ended")
            }

            Event.PayloadCase.BUILD_JOB_ROUTED -> {
                val p = ev.buildJobRouted
                val jobs = next.jobs.map { j ->
                    if (j.id == p.jobId) ProtoMappers.applyBuildJobRouted(j, p) else j
                }
                next = next.copy(jobs = jobs).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.LOCK_WAITING -> {
                val p = ev.lockWaiting
                next = next.copy(
                    locks = upsertLock(
                        next.locks,
                        LockState(
                            resource = p.resource,
                            state = "waiting",
                            holderTurnId = p.holderTurnId,
                            fencingToken = p.fencingToken,
                            waitingTurnId = p.waitingTurnId,
                        ),
                    ),
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.LOCK_ACQUIRED -> {
                val p = ev.lockAcquired
                next = next.copy(
                    locks = upsertLock(
                        next.locks,
                        LockState(
                            resource = p.resource,
                            state = "held",
                            holderTurnId = p.holderTurnId,
                            fencingToken = p.fencingToken,
                            waitingTurnId = "",
                        ),
                    ),
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.LOCK_RELEASED -> {
                val res = ev.lockReleased.resource
                next = next.copy(locks = next.locks.filterNot { it.resource == res })
                    .touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.SIDE_EFFECT_PLANNED -> {
                if (ev.sideEffectPlanned.hasSideEffect()) {
                    next = next.copy(
                        sideEffects = upsertSideEffect(next.sideEffects, ProtoMappers.sideEffect(ev.sideEffectPlanned.sideEffect)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.SIDE_EFFECT_CONFIRMED -> {
                if (ev.sideEffectConfirmed.hasSideEffect()) {
                    next = next.copy(
                        sideEffects = upsertSideEffect(next.sideEffects, ProtoMappers.sideEffect(ev.sideEffectConfirmed.sideEffect)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.SIDE_EFFECT_FAILED -> {
                if (ev.sideEffectFailed.hasSideEffect()) {
                    next = next.copy(
                        sideEffects = upsertSideEffect(next.sideEffects, ProtoMappers.sideEffect(ev.sideEffectFailed.sideEffect)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.SIDE_EFFECT_UNCERTAIN -> {
                if (ev.sideEffectUncertain.hasSideEffect()) {
                    next = next.copy(
                        sideEffects = upsertSideEffect(next.sideEffects, ProtoMappers.sideEffect(ev.sideEffectUncertain.sideEffect)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.CATCHUP_UPDATED -> {
                val p = ev.catchupUpdated
                if (p.hasCard()) {
                    val c = p.card
                    next = next.copy(
                        catchUp = CatchUpCardState(
                            threadId = c.threadId,
                            text = c.text,
                            updatedAt = c.updatedAt,
                            updatedBy = c.updatedBy,
                            version = c.version,
                            coversUpToSeq = c.coversUpToSeq,
                        ),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.COMMENT_ADDED -> {
                val p = ev.commentAdded
                if (p.hasMessage()) {
                    val msg = ProtoMappers.message(p.message)
                    next = next.copy(
                        messages = upsertMessage(next.messages, msg),
                        typingMemberIds = next.typingMemberIds.filterNot { it == msg.senderId },
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.REACTION_CHANGED -> {
                val p = ev.reactionChanged
                val updatedReactions = ProtoMappers.reactions(p.reactionsList)
                next = next.copy(
                    messages = next.messages.map { m ->
                        if (m.id == p.messageId) m.copy(reactions = updatedReactions) else m
                    },
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.DECISION_PINNED -> {
                val p = ev.decisionPinned
                if (p.hasDecision()) {
                    val d = p.decision
                    val rec = DecisionRecord(
                        id = d.id,
                        threadId = d.threadId,
                        messageId = d.messageId,
                        what = d.what,
                        why = d.why,
                        who = d.who,
                        at = d.at,
                    )
                    val idx = next.decisions.indexOfFirst { it.id == rec.id }
                    val decisions = if (idx >= 0) {
                        next.decisions.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.decisions + rec
                    }
                    next = next.copy(decisions = decisions).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.THREAD_RENAMED -> {
                val p = ev.threadRenamed
                if (p.hasThread()) {
                    val updated = next.thread?.copy(title = p.thread.title) ?: ProtoMappers.thread(p.thread)
                    next = next.copy(thread = updated).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.THREAD_STATUS -> {
                val p = ev.threadStatus
                if (p.hasThread()) {
                    val t = p.thread
                    val updated = next.thread?.copy(
                        status = t.status.name,
                        waitingReason = t.waitingReason,
                    ) ?: ProtoMappers.thread(t)
                    next = next.copy(
                        thread = updated,
                        waiting = if (t.status != ThreadStatus.THREAD_STATUS_WAITING) null else next.waiting,
                        interrupted = if (t.status != ThreadStatus.THREAD_STATUS_INTERRUPTED) null else next.interrupted,
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.THREAD_INTERRUPTED -> {
                val p = ev.threadInterrupted
                val lastTurn = next.runningTurn?.copy(state = TurnState.TURN_STATE_INTERRUPTED.name) ?: next.lastTurn
                next = next.copy(
                    interrupted = InterruptedState(
                        confirmed = p.confirmedList.toList(),
                        uncertain = p.uncertainList.toList(),
                    ),
                    thread = next.thread?.copy(
                        status = ThreadStatus.THREAD_STATUS_INTERRUPTED.name,
                        waitingReason = "",
                    ),
                    lastTurn = lastTurn,
                    runningTurn = null,
                    waiting = null,
                    pendingQuestion = null,
                ).touchMeta(ev).copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.THREAD_MOVED_TO_PROJECT -> {
                val p = ev.threadMovedToProject
                if (p.hasThread()) {
                    val t = p.thread
                    val updated = next.thread?.copy(
                        projectId = t.projectId,
                        visibility = t.visibility.name,
                        title = if (t.title.isNotEmpty()) t.title else next.thread!!.title,
                    ) ?: ProtoMappers.thread(t)
                    next = next.copy(thread = updated).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.RELEASE_SIGNOFF_REQUESTED -> {
                if (ev.releaseSignoffRequested.hasRequest()) {
                    next = next.copy(
                        signoffs = upsertSignOff(next.signoffs, ProtoMappers.signOff(ev.releaseSignoffRequested.request)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            Event.PayloadCase.RELEASE_SIGNOFF_UPDATED -> {
                if (ev.releaseSignoffUpdated.hasRequest()) {
                    next = next.copy(
                        signoffs = upsertSignOff(next.signoffs, ProtoMappers.signOff(ev.releaseSignoffUpdated.request)),
                    ).touchMeta(ev)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }

            else -> {
                next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
            }
        }

        return next
    }

    private fun applyJobEvent(
        state: ThreadState,
        ev: Event,
        payload: BuildJobPayload,
        kind: String,
    ): ThreadState {
        val existing = if (payload.hasJob()) state.jobs.firstOrNull { it.id == payload.job.id } else null
        val rec = ProtoMappers.applyBuildJobPayload(existing, payload, kind)
        return state.copy(jobs = upsertJob(state.jobs, rec))
            .touchMeta(ev)
            .copy(lastOutcome = ReduceOutcome.APPLIED)
    }

    private fun upsertMessage(list: List<MessageRecord>, msg: MessageRecord): List<MessageRecord> {
        val idx = list.indexOfFirst { it.id == msg.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = msg } else list + msg
    }

    private fun upsertTool(list: List<AgentToolState>, t: AgentTool): List<AgentToolState> {
        val idx = list.indexOfFirst { it.callId == t.callId }
        if (idx >= 0) {
            val cur = list[idx]
            val merged = cur.copy(
                turnId = t.turnId.ifEmpty { cur.turnId },
                tool = t.tool.ifEmpty { cur.tool },
                title = t.title.ifEmpty { cur.title },
                inputSummary = t.inputSummary.ifEmpty { cur.inputSummary },
                outputSummary = t.outputSummary.ifEmpty { cur.outputSummary },
                state = t.state.ifEmpty { cur.state },
                exitCode = if (t.hasExitCode()) t.exitCode else cur.exitCode,
            )
            return list.toMutableList().apply { this[idx] = merged }
        }
        return list + AgentToolState(
            turnId = t.turnId,
            callId = t.callId,
            tool = t.tool,
            title = t.title,
            inputSummary = t.inputSummary,
            outputSummary = t.outputSummary,
            state = t.state,
            exitCode = if (t.hasExitCode()) t.exitCode else null,
        )
    }

    private fun upsertApproval(list: List<ApprovalState>, a: ApprovalPayload): List<ApprovalState> {
        val rec = ApprovalState(
            approvalId = a.approvalId,
            category = a.category,
            state = a.state,
            feishuInstance = a.feishuInstance,
            deadline = if (a.hasDeadline()) a.deadline else null,
            summary = a.summary,
        )
        val idx = list.indexOfFirst { it.approvalId == rec.approvalId }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun upsertLock(list: List<LockState>, l: LockState): List<LockState> {
        val idx = list.indexOfFirst { it.resource == l.resource }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = l } else list + l
    }

    private fun upsertSideEffect(list: List<SideEffectRecord>, se: SideEffectRecord): List<SideEffectRecord> {
        val idx = list.indexOfFirst { it.id == se.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = se } else list + se
    }
}

internal fun upsertJob(list: List<BuildJobRecord>, rec: BuildJobRecord): List<BuildJobRecord> {
    val idx = list.indexOfFirst { it.id == rec.id }
    return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
}

internal fun upsertSignOff(list: List<SignOffRequestRecord>, rec: SignOffRequestRecord): List<SignOffRequestRecord> {
    val idx = list.indexOfFirst { it.requestId == rec.requestId }
    return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
}
