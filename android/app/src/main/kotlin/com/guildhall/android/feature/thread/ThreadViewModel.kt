package com.guildhall.android.feature.thread

import com.guildhall.android.feature.common.MemoryPressureModel
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.android.feature.common.WindowBannerModel
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.reducers.ThreadReducer
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.CatchUpCardState
import com.guildhall.core.model.DecisionRecord
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.MessageRecord
import com.guildhall.core.model.ReactionState
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.StreamTopic
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.core.model.ThreadState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.core.net.GuildRpcClient
import com.guildhall.v1.AddCommentRequest
import com.guildhall.v1.CancelJobRequest
import com.guildhall.v1.ContinueRequest
import com.guildhall.v1.EditCatchUpCardRequest
import com.guildhall.v1.EditQueuedMessageRequest
import com.guildhall.v1.MessageKind
import com.guildhall.v1.MessageMode
import com.guildhall.v1.MessageState
import com.guildhall.v1.PinDecisionRequest
import com.guildhall.v1.ReactRequest
import com.guildhall.v1.ResolveSideEffectRequest
import com.guildhall.v1.RestartRequest
import com.guildhall.v1.RetryJobRequest
import com.guildhall.v1.SendMessageRequest
import com.guildhall.v1.ServerFrame
import com.guildhall.v1.SideEffectAction
import com.guildhall.v1.SideEffectState
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffReleaseRequest
import com.guildhall.v1.SignOffState
import com.guildhall.v1.StopTurnRequest
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.TurnState
import com.guildhall.v1.WithdrawQueuedMessageRequest
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import java.time.ZoneId

/**
 * Injectable RPC gateway for all P05 Thread §9.1 respond actions (enables deterministic JVM/Robolectric testing).
 */
interface ThreadActionGateway {
    suspend fun sendMessage(req: SendMessageRequest): MessageRecord?
    suspend fun editQueuedMessage(req: EditQueuedMessageRequest): MessageRecord?
    suspend fun withdrawQueuedMessage(req: WithdrawQueuedMessageRequest): MessageRecord?
    suspend fun stopTurn(req: StopTurnRequest)
    suspend fun continueThread(req: ContinueRequest): String
    suspend fun restartThread(req: RestartRequest): String
    suspend fun resolveSideEffect(req: ResolveSideEffectRequest): SideEffectRecord?
    suspend fun addComment(req: AddCommentRequest): MessageRecord?
    suspend fun react(req: ReactRequest): List<ReactionState>
    suspend fun pinDecision(req: PinDecisionRequest): DecisionRecord?
    suspend fun editCatchUpCard(req: EditCatchUpCardRequest): CatchUpCardState?
    suspend fun signOffRelease(req: SignOffReleaseRequest): SignOffRequestRecord?
    suspend fun cancelJob(req: CancelJobRequest): BuildJobRecord?
    suspend fun retryJob(req: RetryJobRequest): BuildJobRecord?
}

class RpcThreadActionGateway(private val rpc: GuildRpcClient) : ThreadActionGateway {
    override suspend fun sendMessage(req: SendMessageRequest): MessageRecord? {
        val resp = rpc.sendMessage(req)
        return if (resp.hasMessage()) com.guildhall.core.data.reducers.ProtoMappers.message(resp.message) else null
    }

    override suspend fun editQueuedMessage(req: EditQueuedMessageRequest): MessageRecord? {
        val resp = rpc.editQueuedMessage(req)
        return if (resp.hasMessage()) com.guildhall.core.data.reducers.ProtoMappers.message(resp.message) else null
    }

    override suspend fun withdrawQueuedMessage(req: WithdrawQueuedMessageRequest): MessageRecord? {
        val resp = rpc.withdrawQueuedMessage(req)
        return if (resp.hasMessage()) com.guildhall.core.data.reducers.ProtoMappers.message(resp.message) else null
    }

    override suspend fun stopTurn(req: StopTurnRequest) {
        rpc.stopTurn(req)
    }

    override suspend fun continueThread(req: ContinueRequest): String = rpc.continueThread(req).turnId

    override suspend fun restartThread(req: RestartRequest): String = rpc.restartThread(req).turnId

    override suspend fun resolveSideEffect(req: ResolveSideEffectRequest): SideEffectRecord? {
        val resp = rpc.resolveSideEffect(req)
        return if (resp.hasSideEffect()) com.guildhall.core.data.reducers.ProtoMappers.sideEffect(resp.sideEffect) else null
    }

    override suspend fun addComment(req: AddCommentRequest): MessageRecord? {
        val resp = rpc.addComment(req)
        return if (resp.hasMessage()) com.guildhall.core.data.reducers.ProtoMappers.message(resp.message) else null
    }

    override suspend fun react(req: ReactRequest): List<ReactionState> =
        com.guildhall.core.data.reducers.ProtoMappers.reactions(rpc.react(req).reactionsList)

    override suspend fun pinDecision(req: PinDecisionRequest): DecisionRecord? {
        val resp = rpc.pinDecision(req)
        if (!resp.hasDecision()) return null
        val d = resp.decision
        return DecisionRecord(d.id, d.threadId, d.messageId, d.what, d.why, d.who, d.at)
    }

    override suspend fun editCatchUpCard(req: EditCatchUpCardRequest): CatchUpCardState? {
        val resp = rpc.editCatchUpCard(req)
        if (!resp.hasCard()) return null
        val c = resp.card
        return CatchUpCardState(c.threadId, c.text, c.updatedAt, c.updatedBy, c.version, c.coversUpToSeq)
    }

    override suspend fun signOffRelease(req: SignOffReleaseRequest): SignOffRequestRecord? {
        val resp = rpc.signOffRelease(req)
        return if (resp.hasRequest()) com.guildhall.core.data.reducers.ProtoMappers.signOff(resp.request) else null
    }

    override suspend fun cancelJob(req: CancelJobRequest): BuildJobRecord? {
        val resp = rpc.cancelJob(req)
        return if (resp.hasJob()) com.guildhall.core.data.reducers.ProtoMappers.buildJob(resp.job) else null
    }

    override suspend fun retryJob(req: RetryJobRequest): BuildJobRecord? {
        val resp = rpc.retryJob(req)
        return if (resp.hasJob()) com.guildhall.core.data.reducers.ProtoMappers.buildJob(resp.job) else null
    }
}

data class ThreadUiState(
    val threadId: String = "",
    val threadState: ThreadState = ThreadState(),
    val timelineItems: List<ThreadTimelineItem> = emptyList(),
    val highlightedSeq: Long? = null,
    val highlightedItemIndex: Int? = null,
    val composerText: String = "",
    val composerMode: ThreadComposerMode = ThreadComposerMode.QUEUE,
    val editingQueuedMessageId: String? = null,
    val editingQueuedText: String = "",
    val continueNoteText: String = "",
    val isInterrupted: Boolean = false,
    val interruptedSummary: ThreadInterruptedSummary = ThreadInterruptedSummary(),
    val isTurnRunning: Boolean = false,
    val windowStatus: WindowStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val windowBanner: WindowBannerModel? = null,
    val memoryPressure: MemoryPressureModel? = null,
    val nowMs: Long = 0L,
    val isBusy: Boolean = false,
    val errorMessage: String? = null,
)

/**
 * MVVM ViewModel for P05 Thread (Dev Plan §9.1, §10.2, §10.8, §19.19, WP-204/WP-211).
 *
 * Implements:
 * - Pure reducer stream updates (`applyFrame`) + O(N) timeline projection with stable keys & `contentType`
 * - Interrupted thread handling separating Confirmed vs Uncertain side effects with explicit
 *   `ResolveSideEffect` (`CHECKED_DONE`, `RUN_AGAIN`, `DISCARD`) + `Continue` / `Restart` (NEVER auto-replayed!)
 * - All §9.1 respond actions: Send/Queue, Steer, Stop, Edit/Withdraw queued message, Catch-up edit,
 *   Comments, Reactions, Pin decision, Release sign-off (never "Approve"), Job Cancel/Retry
 * - V6 dynamic exclusive-window banner (`{start}`, `{end}`, `{countdown}`), manual run-now attribution,
 *   nullable queue ETA, and memory-pressure banner
 * - Deep-link `?seq=<n>` scroll target calculation & highlight
 */
class ThreadViewModel(
    val threadId: String,
    private val currentMemberId: String = "",
    private val gateway: ThreadActionGateway? = null,
    private val outboxManager: OutboxManager? = null,
    private val clock: GuildClock = SystemGuildClock,
    private val zoneId: ZoneId = ZoneId.systemDefault(),
    initialThreadState: ThreadState = ThreadReducer.initial(StreamTopic.thread(threadId)),
    initialHighlightSeq: Long? = null,
) {
    private var threadState: ThreadState = initialThreadState
    private var hubStatus: HubStatusState? = null
    private var queueManualWindow: ManualWindowState? = null
    private var locale: GuildLocale = GuildLocale.EN
    private var highlightedSeq: Long? = initialHighlightSeq
    private var jobLogTails: Map<String, String> = emptyMap()
    private var offlinePending: List<ThreadTimelineItem.OfflinePending> = emptyList()

    private val _uiState = MutableStateFlow(
        ThreadUiState(
            threadId = threadId,
            threadState = initialThreadState,
            highlightedSeq = initialHighlightSeq,
            nowMs = clock.nowMs(),
        ),
    )
    val uiState: StateFlow<ThreadUiState> = _uiState.asStateFlow()

    init {
        recompute(clock.nowMs())
    }

    fun setThreadState(state: ThreadState, nowMs: Long = clock.nowMs()) {
        threadState = state
        recompute(nowMs)
    }

    fun applyFrame(frame: ServerFrame, nowMs: Long = clock.nowMs()) {
        threadState = ThreadReducer.reduce(threadState, frame)
        recompute(nowMs)
    }

    fun updateEnvironment(
        hubStatus: HubStatusState? = this.hubStatus,
        queueManualWindow: ManualWindowState? = this.queueManualWindow,
        locale: GuildLocale = this.locale,
        jobLogTails: Map<String, String> = this.jobLogTails,
        nowMs: Long = clock.nowMs(),
    ) {
        this.hubStatus = hubStatus
        this.queueManualWindow = queueManualWindow
        this.locale = locale
        this.jobLogTails = jobLogTails
        recompute(nowMs)
    }

    fun jumpToSeq(seq: Long?) {
        highlightedSeq = seq
        recompute(clock.nowMs())
    }

    fun updateComposerText(text: String) {
        _uiState.update { it.copy(composerText = text, errorMessage = null) }
    }

    fun setComposerMode(mode: ThreadComposerMode) {
        _uiState.update { it.copy(composerMode = mode) }
    }

    fun updateContinueNote(note: String) {
        _uiState.update { it.copy(continueNoteText = note) }
    }

    fun beginEditQueuedMessage(message: MessageRecord) {
        _uiState.update {
            it.copy(
                editingQueuedMessageId = message.id,
                editingQueuedText = message.text,
                errorMessage = null,
            )
        }
    }

    fun updateEditingQueuedText(text: String) {
        _uiState.update { it.copy(editingQueuedText = text) }
    }

    fun cancelEditQueuedMessage() {
        _uiState.update { it.copy(editingQueuedMessageId = null, editingQueuedText = "") }
    }

    /**
     * Sends composer text as Queue prompt, Steer prompt, or Team Comment (never sent to agent).
     * Falls back to offline FIFO outbox for Queue/Steer prompts if transport fails.
     */
    suspend fun submitComposer(): Boolean {
        val text = _uiState.value.composerText.trim()
        if (text.isEmpty()) return false
        val mode = _uiState.value.composerMode
        val nowMs = clock.nowMs()
        val clientMsgId = GuildUUIDv7.generate(nowMs)

        _uiState.update { it.copy(isBusy = true, errorMessage = null) }

        if (mode == ThreadComposerMode.COMMENT) {
            return submitComment(text, replyToId = "", clientMsgId = clientMsgId, nowMs = nowMs)
        }

        val protoMode = if (mode == ThreadComposerMode.STEER) {
            MessageMode.MESSAGE_MODE_STEER
        } else {
            MessageMode.MESSAGE_MODE_QUEUE
        }
        val req = SendMessageRequest.newBuilder()
            .setThread(threadId)
            .setClientMsgId(clientMsgId)
            .setText(text)
            .setMode(protoMode)
            .build()

        val gw = gateway
        return try {
            val created = if (gw != null) {
                gw.sendMessage(req)
            } else {
                MessageRecord(
                    id = "msg_local_${nowMs}",
                    threadId = threadId,
                    seq = nextLocalSeq(),
                    senderId = currentMemberId,
                    clientMsgId = clientMsgId,
                    kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                    mode = protoMode.name,
                    state = MessageState.MESSAGE_STATE_QUEUED.name,
                    text = text,
                    createdAt = nowMs,
                )
            }
            if (created != null) {
                applyLocalMessageAdded(created, isQueued = protoMode == MessageMode.MESSAGE_MODE_QUEUE)
            }
            _uiState.update { it.copy(composerText = "", isBusy = false, errorMessage = null) }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            if (outboxManager != null) {
                val entry = outboxManager.enqueueMessage(
                    threadId = threadId,
                    text = text,
                    mode = protoMode.name,
                    clientMsgId = clientMsgId,
                )
                offlinePending = offlinePending + ThreadTimelineItem.OfflinePending(
                    key = "offline_${entry.clientMsgId}",
                    clientMsgId = entry.clientMsgId,
                    text = entry.text,
                    mode = entry.mode,
                    createdAt = entry.createdAt,
                )
                _uiState.update { it.copy(composerText = "", isBusy = false, errorMessage = null) }
                recompute(nowMs)
                true
            } else {
                _uiState.update { it.copy(isBusy = false, errorMessage = t.message ?: "Send failed") }
                false
            }
        }
    }

    suspend fun answerQuestion(answerText: String): Boolean {
        val trimmed = answerText.trim()
        if (trimmed.isEmpty()) return false
        _uiState.update { it.copy(composerText = trimmed, composerMode = ThreadComposerMode.QUEUE) }
        val ok = submitComposer()
        if (ok) {
            threadState = threadState.copy(pendingQuestion = null)
            recompute(clock.nowMs())
        }
        return ok
    }

    suspend fun addComment(text: String, replyToId: String = ""): Boolean {
        val trimmed = text.trim()
        if (trimmed.isEmpty()) return false
        val nowMs = clock.nowMs()
        return submitComment(trimmed, replyToId, GuildUUIDv7.generate(nowMs), nowMs)
    }

    private suspend fun submitComment(
        text: String,
        replyToId: String,
        clientMsgId: String,
        nowMs: Long,
    ): Boolean {
        val req = AddCommentRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThreadId(threadId)
            .setClientMsgId(clientMsgId)
            .setText(text)
            .setReplyToId(replyToId)
            .build()
        return try {
            val gw = gateway
            val msg = if (gw != null) {
                gw.addComment(req)
            } else {
                MessageRecord(
                    id = "cmt_local_$nowMs",
                    threadId = threadId,
                    seq = nextLocalSeq(),
                    senderId = currentMemberId,
                    clientMsgId = clientMsgId,
                    kind = MessageKind.MESSAGE_KIND_COMMENT.name,
                    mode = MessageMode.MESSAGE_MODE_UNSPECIFIED.name,
                    state = MessageState.MESSAGE_STATE_POSTED.name,
                    text = text,
                    createdAt = nowMs,
                    replyToId = replyToId,
                )
            }
            if (msg != null) {
                applyLocalMessageAdded(msg, isQueued = false)
            }
            _uiState.update { it.copy(composerText = "", isBusy = false, errorMessage = null) }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(isBusy = false, errorMessage = t.message ?: "Comment failed") }
            false
        }
    }

    suspend fun saveEditedQueuedMessage(): Boolean {
        val msgId = _uiState.value.editingQueuedMessageId ?: return false
        val newText = _uiState.value.editingQueuedText.trim()
        if (newText.isEmpty()) return false
        val nowMs = clock.nowMs()
        val req = EditQueuedMessageRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setMessageId(msgId)
            .setText(newText)
            .build()
        return try {
            val gw = gateway
            val updated = if (gw != null) {
                gw.editQueuedMessage(req)
            } else {
                threadState.queued.firstOrNull { it.id == msgId }?.copy(text = newText)
            }
            if (updated != null) {
                threadState = threadState.copy(
                    messages = threadState.messages.map { if (it.id == updated.id) updated else it },
                    queued = threadState.queued.map { if (it.id == updated.id) updated else it },
                )
            }
            _uiState.update { it.copy(editingQueuedMessageId = null, editingQueuedText = "", errorMessage = null) }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Edit failed") }
            false
        }
    }

    suspend fun withdrawQueuedMessage(messageId: String): Boolean {
        val nowMs = clock.nowMs()
        val req = WithdrawQueuedMessageRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setMessageId(messageId)
            .build()
        return try {
            val gw = gateway
            val withdrawn = if (gw != null) {
                gw.withdrawQueuedMessage(req)
            } else {
                threadState.queued.firstOrNull { it.id == messageId }
                    ?.copy(state = MessageState.MESSAGE_STATE_WITHDRAWN.name)
            }
            val nextQueued = threadState.queued.filterNot { it.id == messageId }
            val nextMessages = if (withdrawn != null) {
                threadState.messages.map { if (it.id == messageId) withdrawn else it }
            } else {
                threadState.messages
            }
            threadState = threadState.copy(
                messages = nextMessages,
                queued = nextQueued,
                thread = threadState.thread?.copy(queuedMessages = nextQueued.size),
            )
            if (_uiState.value.editingQueuedMessageId == messageId) {
                _uiState.update { it.copy(editingQueuedMessageId = null, editingQueuedText = "") }
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Withdraw failed") }
            false
        }
    }

    suspend fun stopRunningTurn(): Boolean {
        val turnId = threadState.runningTurn?.id.orEmpty()
        val nowMs = clock.nowMs()
        val req = StopTurnRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThreadId(threadId)
            .setTurnId(turnId)
            .build()
        return try {
            gateway?.stopTurn(req)
            val endedTurn = threadState.runningTurn?.copy(state = TurnState.TURN_STATE_STOPPED.name, endedAt = nowMs)
            threadState = threadState.copy(
                runningTurn = null,
                lastTurn = endedTurn ?: threadState.lastTurn,
                thread = threadState.thread?.copy(status = ThreadStatus.THREAD_STATUS_STOPPED.name, waitingReason = ""),
            )
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Stop failed") }
            false
        }
    }

    suspend fun continueInterruptedThread(): Boolean {
        val nowMs = clock.nowMs()
        val note = _uiState.value.continueNoteText.trim()
        val builder = ContinueRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThread(threadId)
        if (note.isNotEmpty()) builder.setNote(note)
        return try {
            gateway?.continueThread(builder.build())
            threadState = threadState.copy(
                interrupted = null,
                thread = threadState.thread?.copy(status = ThreadStatus.THREAD_STATUS_RUNNING.name, waitingReason = ""),
            )
            _uiState.update { it.copy(continueNoteText = "", errorMessage = null) }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Continue failed") }
            false
        }
    }

    suspend fun restartInterruptedThread(): Boolean {
        val nowMs = clock.nowMs()
        val req = RestartRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThread(threadId)
            .build()
        return try {
            gateway?.restartThread(req)
            threadState = threadState.copy(
                interrupted = null,
                thread = threadState.thread?.copy(status = ThreadStatus.THREAD_STATUS_RUNNING.name, waitingReason = ""),
            )
            _uiState.update { it.copy(continueNoteText = "", errorMessage = null) }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Restart failed") }
            false
        }
    }

    /**
     * Explicit per-item resolution of Uncertain/Planned side effects (Master Plan 7.6, Part 11.3).
     * NEVER invoked automatically!
     */
    suspend fun resolveSideEffect(sideEffectId: String, action: SideEffectAction): Boolean {
        val nowMs = clock.nowMs()
        val req = ResolveSideEffectRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setId(sideEffectId)
            .setAction(action)
            .build()
        return try {
            val gw = gateway
            val resolved = if (gw != null) {
                gw.resolveSideEffect(req)
            } else {
                val targetState = when (action) {
                    SideEffectAction.SIDE_EFFECT_ACTION_CHECKED_DONE -> SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name
                    SideEffectAction.SIDE_EFFECT_ACTION_RUN_AGAIN -> SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name
                    SideEffectAction.SIDE_EFFECT_ACTION_DISCARD -> SideEffectState.SIDE_EFFECT_STATE_DISCARDED.name
                    else -> SideEffectState.SIDE_EFFECT_STATE_UNCERTAIN.name
                }
                threadState.sideEffects.firstOrNull { it.id == sideEffectId }?.copy(
                    state = targetState,
                    resolvedBy = currentMemberId,
                    resolution = action.name,
                    updatedAt = nowMs,
                )
            }
            if (resolved != null) {
                threadState = threadState.copy(
                    sideEffects = threadState.sideEffects.map { if (it.id == sideEffectId) resolved else it },
                )
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Failed to resolve side effect") }
            false
        }
    }

    suspend fun toggleReaction(messageId: String, emoji: String): Boolean {
        val nowMs = clock.nowMs()
        val existing = threadState.messages.firstOrNull { it.id == messageId }
        val alreadyReacted = existing?.reactions?.any {
            it.emoji == emoji && it.memberIds.contains(currentMemberId)
        } == true
        val req = ReactRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setMessageId(messageId)
            .setEmoji(emoji)
            .setRemove(alreadyReacted)
            .build()
        return try {
            val gw = gateway
            val updatedReactions = if (gw != null) {
                gw.react(req)
            } else {
                val base = existing?.reactions.orEmpty().toMutableList()
                val idx = base.indexOfFirst { it.emoji == emoji }
                val actor = currentMemberId.ifBlank { "mem_local" }
                if (idx >= 0) {
                    val members = base[idx].memberIds.toMutableList()
                    if (alreadyReacted) members.remove(actor) else members.add(actor)
                    if (members.isEmpty()) base.removeAt(idx) else base[idx] = base[idx].copy(memberIds = members)
                } else if (!alreadyReacted) {
                    base.add(ReactionState(emoji = emoji, memberIds = listOf(actor)))
                }
                base
            }
            threadState = threadState.copy(
                messages = threadState.messages.map {
                    if (it.id == messageId) it.copy(reactions = updatedReactions) else it
                },
            )
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Reaction failed") }
            false
        }
    }

    suspend fun pinDecision(messageId: String, what: String, why: String): Boolean {
        val cleanWhat = what.trim()
        if (cleanWhat.isEmpty()) return false
        val nowMs = clock.nowMs()
        val req = PinDecisionRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThreadId(threadId)
            .setMessageId(messageId)
            .setWhat(cleanWhat)
            .setWhy(why.trim())
            .build()
        return try {
            val gw = gateway
            val dec = if (gw != null) {
                gw.pinDecision(req)
            } else {
                DecisionRecord(
                    id = "dec_local_$nowMs",
                    threadId = threadId,
                    messageId = messageId,
                    what = cleanWhat,
                    why = why.trim(),
                    who = currentMemberId,
                    at = nowMs,
                )
            }
            if (dec != null) {
                threadState = threadState.copy(decisions = threadState.decisions + dec)
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Pin decision failed") }
            false
        }
    }

    suspend fun editCatchUpCard(newText: String): Boolean {
        val trimmed = newText.trim()
        if (trimmed.isEmpty()) return false
        val nowMs = clock.nowMs()
        val expectedVersion = threadState.catchUp?.version ?: 0L
        val req = EditCatchUpCardRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setThreadId(threadId)
            .setText(trimmed)
            .setExpectedVersion(expectedVersion)
            .build()
        return try {
            val gw = gateway
            val updated = if (gw != null) {
                gw.editCatchUpCard(req)
            } else {
                CatchUpCardState(
                    threadId = threadId,
                    text = trimmed,
                    updatedAt = nowMs,
                    updatedBy = currentMemberId,
                    version = expectedVersion + 1L,
                    coversUpToSeq = threadState.lastSeq,
                )
            }
            if (updated != null) {
                threadState = threadState.copy(catchUp = updated)
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Catch-up edit failed") }
            false
        }
    }

    suspend fun signOffRelease(requestId: String, decision: SignOffDecision, note: String = ""): Boolean {
        val nowMs = clock.nowMs()
        val req = SignOffReleaseRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setRequestId(requestId)
            .setDecision(decision)
            .setNote(note)
            .build()
        return try {
            val gw = gateway
            val updated = if (gw != null) {
                gw.signOffRelease(req)
            } else {
                val nextState = if (decision == SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF) {
                    SignOffState.SIGN_OFF_STATE_SIGNED_OFF.name
                } else {
                    SignOffState.SIGN_OFF_STATE_DECLINED.name
                }
                threadState.signoffs.firstOrNull { it.requestId == requestId }?.copy(state = nextState)
            }
            if (updated != null) {
                threadState = threadState.copy(
                    signoffs = threadState.signoffs.map { if (it.requestId == requestId) updated else it },
                )
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Release sign-off failed") }
            false
        }
    }

    suspend fun cancelJob(jobId: String): Boolean {
        val nowMs = clock.nowMs()
        val req = CancelJobRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setJobId(jobId)
            .build()
        return try {
            val updated = gateway?.cancelJob(req)
                ?: threadState.jobs.firstOrNull { it.id == jobId }
                    ?.copy(state = com.guildhall.v1.JobState.JOB_STATE_CANCELLED.name)
            if (updated != null) {
                threadState = threadState.copy(
                    jobs = threadState.jobs.map { if (it.id == jobId) updated else it },
                )
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Cancel job failed") }
            false
        }
    }

    suspend fun retryJob(jobId: String): Boolean {
        val nowMs = clock.nowMs()
        val req = RetryJobRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
            .setJobId(jobId)
            .build()
        return try {
            val retried = gateway?.retryJob(req)
            if (retried != null) {
                threadState = threadState.copy(jobs = threadState.jobs + retried)
            }
            recompute(nowMs)
            true
        } catch (t: Throwable) {
            _uiState.update { it.copy(errorMessage = t.message ?: "Retry job failed") }
            false
        }
    }

    private fun applyLocalMessageAdded(msg: MessageRecord, isQueued: Boolean) {
        val nextMessages = if (threadState.messages.any { it.id == msg.id }) {
            threadState.messages.map { if (it.id == msg.id) msg else it }
        } else {
            threadState.messages + msg
        }
        val nextQueued = if (isQueued && msg.state == MessageState.MESSAGE_STATE_QUEUED.name) {
            if (threadState.queued.any { it.id == msg.id }) {
                threadState.queued.map { if (it.id == msg.id) msg else it }
            } else {
                threadState.queued + msg
            }
        } else {
            threadState.queued
        }
        threadState = threadState.copy(
            messages = nextMessages,
            queued = nextQueued,
            thread = threadState.thread?.copy(queuedMessages = nextQueued.size),
        )
    }

    private fun nextLocalSeq(): Long {
        val maxMsg = threadState.messages.maxOfOrNull { it.seq } ?: 0L
        return maxOf(threadState.lastSeq, maxMsg) + 1L
    }

    private fun recompute(nowMs: Long) {
        val items = ThreadTimelineBuilder.build(
            state = threadState,
            highlightedSeq = highlightedSeq,
            jobLogTails = jobLogTails,
            offlinePending = offlinePending,
        )
        val highlightIdx = highlightedSeq?.let { target ->
            items.indexOfFirst { it.seq == target }.takeIf { it >= 0 }
        }
        val interruptedSummary = ThreadTimelineBuilder.buildInterruptedSummary(threadState)
        val isInterrupted = threadState.thread?.status == ThreadStatus.THREAD_STATUS_INTERRUPTED.name ||
            threadState.interrupted != null ||
            interruptedSummary.uncertainCount > 0

        val isRunning = threadState.runningTurn != null ||
            threadState.thread?.status == ThreadStatus.THREAD_STATUS_RUNNING.name

        val hasWaitingCodingTurn = threadState.waiting?.reason == "exclusive_window" ||
            threadState.waiting?.reason == "heavy_window" ||
            (threadState.thread?.status == ThreadStatus.THREAD_STATUS_WAITING.name &&
                (threadState.thread?.waitingReason == "exclusive_window" ||
                    threadState.thread?.waitingReason == "heavy_window"))

        val hasQueuedHeavyJob = threadState.jobs.any {
            V6BuildQueuePresentation.isQueuedOrHeldState(it.state) &&
                V6BuildQueuePresentation.isHeavyJob(it)
        }

        val effectiveManualWindow = queueManualWindow
            ?: threadState.jobs.firstNotNullOfOrNull { it.manualWindow }

        val windowBanner = V6BuildQueuePresentation.resolveWindowBanner(
            hubStatus = hubStatus,
            waiting = threadState.waiting,
            hasWaitingCodingTurn = hasWaitingCodingTurn,
            hasQueuedHeavyJob = hasQueuedHeavyJob,
            queueManualWindow = effectiveManualWindow,
            nowMs = nowMs,
            locale = locale,
            zoneId = zoneId,
        )

        val memoryPressure = V6BuildQueuePresentation.resolveMemoryPressure(
            hubStatus = hubStatus,
            waiting = threadState.waiting,
        )

        _uiState.update {
            it.copy(
                threadId = threadId,
                threadState = threadState,
                timelineItems = items,
                highlightedSeq = highlightedSeq,
                highlightedItemIndex = highlightIdx,
                isInterrupted = isInterrupted,
                interruptedSummary = interruptedSummary,
                isTurnRunning = isRunning,
                windowStatus = hubStatus?.window,
                queueManualWindow = effectiveManualWindow,
                windowBanner = windowBanner,
                memoryPressure = memoryPressure,
                nowMs = nowMs,
            )
        }
    }
}
