package com.guildhall.android.feature.thread

import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.model.AgentQuestionState
import com.guildhall.core.model.AgentToolState
import com.guildhall.core.model.ApprovalState
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.DecisionRecord
import com.guildhall.core.model.MessageRecord
import com.guildhall.core.model.PlanStepState
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.StreamingTextState
import com.guildhall.core.model.ThreadState
import com.guildhall.v1.MessageKind
import com.guildhall.v1.MessageState
import com.guildhall.v1.SideEffectState
import java.util.Base64

/**
 * Stable content types for P05 `LazyColumn` item composition reuse (Dev Plan §10.2, §10.8, WP-211).
 */
enum class ThreadTimelineContentType {
    USER_MESSAGE,
    AGENT_MESSAGE,
    COMMENT,
    SYSTEM_NOTICE,
    STREAMING_DELTA,
    PLAN_CARD,
    TOOL_CALL,
    BUILD_CARD,
    DECISION,
    APPROVAL_NOTICE,
    RELEASE_SIGNOFF,
    AGENT_QUESTION,
    OFFLINE_PENDING,
}

enum class ThreadComposerMode {
    QUEUE,
    STEER,
    COMMENT,
}

/**
 * Immutable timeline row model with guaranteed stable `key` and explicit `contentType`.
 */
sealed interface ThreadTimelineItem {
    val key: String
    val contentType: ThreadTimelineContentType
    val seq: Long?

    data class UserMessage(
        override val key: String,
        override val seq: Long?,
        val message: MessageRecord,
        val isHighlighted: Boolean = false,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.USER_MESSAGE
    }

    data class AgentMessage(
        override val key: String,
        override val seq: Long?,
        val message: MessageRecord,
        val backendLabel: String,
        val isCoderDispatch: Boolean,
        val isHighlighted: Boolean = false,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.AGENT_MESSAGE
    }

    data class Comment(
        override val key: String,
        override val seq: Long?,
        val message: MessageRecord,
        val isHighlighted: Boolean = false,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.COMMENT
    }

    data class SystemNotice(
        override val key: String,
        override val seq: Long?,
        val title: String,
        val detail: String,
        val tone: GuildBadgeTone,
        val icon: GuildIcon,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.SYSTEM_NOTICE
    }

    data class StreamingDelta(
        override val key: String,
        val streaming: StreamingTextState,
        val backendLabel: String,
        val isCoderDispatch: Boolean,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.STREAMING_DELTA
        override val seq: Long? = null
    }

    data class PlanCard(
        override val key: String,
        val steps: List<PlanStepState>,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.PLAN_CARD
        override val seq: Long? = null
    }

    data class ToolCall(
        override val key: String,
        val tool: AgentToolState,
        val decodedLogText: String,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.TOOL_CALL
        override val seq: Long? = null
    }

    data class BuildCard(
        override val key: String,
        val job: BuildJobRecord,
        val logTailText: String?,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.BUILD_CARD
        override val seq: Long? = null
    }

    data class PinnedDecision(
        override val key: String,
        val decision: DecisionRecord,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.DECISION
        override val seq: Long? = null
    }

    data class ApprovalNotice(
        override val key: String,
        val approval: ApprovalState,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.APPROVAL_NOTICE
        override val seq: Long? = null
    }

    data class ReleaseSignOff(
        override val key: String,
        val signOff: SignOffRequestRecord,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.RELEASE_SIGNOFF
        override val seq: Long? = null
    }

    data class AgentQuestion(
        override val key: String,
        val question: AgentQuestionState,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.AGENT_QUESTION
        override val seq: Long? = null
    }

    data class OfflinePending(
        override val key: String,
        val clientMsgId: String,
        val text: String,
        val mode: String,
        val createdAt: Long,
    ) : ThreadTimelineItem {
        override val contentType = ThreadTimelineContentType.OFFLINE_PENDING
        override val seq: Long? = null
    }
}

data class ThreadInterruptedSummary(
    val confirmedSideEffects: List<SideEffectRecord> = emptyList(),
    val confirmedLabels: List<String> = emptyList(),
    val uncertainSideEffects: List<SideEffectRecord> = emptyList(),
    val uncertainLabels: List<String> = emptyList(),
) {
    val confirmedCount: Int get() = confirmedSideEffects.size + confirmedLabels.size
    val uncertainCount: Int get() = uncertainSideEffects.size + uncertainLabels.size
}

/**
 * Pure O(N) timeline projection from immutable [ThreadState] + offline outbox items + job logs.
 * Guarantees globally unique keys and accurate `contentType` across 1,000+ events.
 */
object ThreadTimelineBuilder {
    fun build(
        state: ThreadState,
        highlightedSeq: Long? = null,
        jobLogTails: Map<String, String> = emptyMap(),
        offlinePending: List<ThreadTimelineItem.OfflinePending> = emptyList(),
    ): List<ThreadTimelineItem> {
        val result = ArrayList<ThreadTimelineItem>(
            state.messages.size + state.tools.size + state.jobs.size + state.decisions.size + 16,
        )
        val seenKeys = HashSet<String>()
        fun uniqueKey(candidate: String): String {
            if (seenKeys.add(candidate)) return candidate
            var n = 2
            while (!seenKeys.add("${candidate}_$n")) n++
            return "${candidate}_$n"
        }

        val activeBackend = state.runningTurn?.backend?.ifBlank { null }
            ?: state.lastTurn?.backend?.ifBlank { null }
            ?: state.thread?.backendOverride?.ifBlank { null }
            ?: "hermes"
        val isCoder = isCoderBackend(activeBackend)

        // 1. Chronological messages (excluding withdrawn items only if marked withdrawn? Keep withdrawn as system notice).
        val sortedMessages = state.messages.sortedWith(compareBy<MessageRecord>({ it.seq }, { it.createdAt }, { it.id }))
        for (msg in sortedMessages) {
            val isHighlighted = highlightedSeq != null && msg.seq == highlightedSeq
            val baseKey = if (msg.id.isNotBlank()) "msg_${msg.id}" else "msg_seq_${msg.seq}"
            when {
                msg.state == MessageState.MESSAGE_STATE_WITHDRAWN.name -> {
                    result.add(
                        ThreadTimelineItem.SystemNotice(
                            key = uniqueKey("withdrawn_$baseKey"),
                            seq = msg.seq.takeIf { it > 0L },
                            title = msg.text.ifBlank { msg.id },
                            detail = msg.state.removePrefix("MESSAGE_STATE_").lowercase(),
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.THREAD,
                        ),
                    )
                }
                msg.kind == MessageKind.MESSAGE_KIND_COMMENT.name -> {
                    result.add(
                        ThreadTimelineItem.Comment(
                            key = uniqueKey("comment_$baseKey"),
                            seq = msg.seq.takeIf { it > 0L },
                            message = msg,
                            isHighlighted = isHighlighted,
                        ),
                    )
                }
                msg.kind == MessageKind.MESSAGE_KIND_SYSTEM.name -> {
                    result.add(
                        ThreadTimelineItem.SystemNotice(
                            key = uniqueKey("sys_$baseKey"),
                            seq = msg.seq.takeIf { it > 0L },
                            title = msg.text,
                            detail = "",
                            tone = GuildBadgeTone.INFO,
                            icon = GuildIcon.ALERT_INFO,
                        ),
                    )
                }
                msg.kind == MessageKind.MESSAGE_KIND_AGENT.name -> {
                    result.add(
                        ThreadTimelineItem.AgentMessage(
                            key = uniqueKey("agent_$baseKey"),
                            seq = msg.seq.takeIf { it > 0L },
                            message = msg,
                            backendLabel = activeBackend,
                            isCoderDispatch = isCoder,
                            isHighlighted = isHighlighted,
                        ),
                    )
                }
                else -> {
                    result.add(
                        ThreadTimelineItem.UserMessage(
                            key = uniqueKey("user_$baseKey"),
                            seq = msg.seq.takeIf { it > 0L },
                            message = msg,
                            isHighlighted = isHighlighted,
                        ),
                    )
                }
            }
        }

        // 2. Pinned decisions.
        for (dec in state.decisions) {
            result.add(
                ThreadTimelineItem.PinnedDecision(
                    key = uniqueKey("decision_${dec.id.ifBlank { dec.messageId }}"),
                    decision = dec,
                ),
            )
        }

        // 3. Agent plan card.
        if (state.plan.isNotEmpty()) {
            val turnKey = state.runningTurn?.id?.ifBlank { "active" } ?: "active"
            result.add(
                ThreadTimelineItem.PlanCard(
                    key = uniqueKey("plan_$turnKey"),
                    steps = state.plan,
                ),
            )
        }

        // 4. Tool calls (with decoded terminal output / long summary for PrecomputedTextCompat).
        for (tool in state.tools) {
            val decoded = decodeToolLog(tool)
            result.add(
                ThreadTimelineItem.ToolCall(
                    key = uniqueKey("tool_${tool.callId.ifBlank { tool.tool }}"),
                    tool = tool,
                    decodedLogText = decoded,
                ),
            )
        }

        // 5. Inline build cards (with queue position, nullable ETA, route, manual window, and PrecomputedText logs).
        for (job in state.jobs) {
            result.add(
                ThreadTimelineItem.BuildCard(
                    key = uniqueKey("build_${job.id}"),
                    job = job,
                    logTailText = jobLogTails[job.id],
                ),
            )
        }

        // 6. Red-line approvals (strictly Feishu-only read-only cards, NEVER Approve button).
        for (approval in state.approvals) {
            result.add(
                ThreadTimelineItem.ApprovalNotice(
                    key = uniqueKey("approval_${approval.approvalId}"),
                    approval = approval,
                ),
            )
        }

        // 7. Release sign-off cards (actionable on mobile: "Sign off release" / "Decline", R6).
        for (signOff in state.signoffs) {
            result.add(
                ThreadTimelineItem.ReleaseSignOff(
                    key = uniqueKey("signoff_${signOff.requestId}"),
                    signOff = signOff,
                ),
            )
        }

        // 8. Live streaming deltas.
        for (stream in state.streamingItems) {
            result.add(
                ThreadTimelineItem.StreamingDelta(
                    key = uniqueKey("stream_${stream.turnId}_${stream.itemId}_${stream.kind}"),
                    streaming = stream,
                    backendLabel = activeBackend,
                    isCoderDispatch = isCoder,
                ),
            )
        }

        // 9. Pending agent question.
        val pendingQ = state.pendingQuestion
        if (pendingQ != null) {
            result.add(
                ThreadTimelineItem.AgentQuestion(
                    key = uniqueKey("question_${pendingQ.turnId.ifBlank { "current" }}"),
                    question = pendingQ,
                ),
            )
        }

        // 10. Offline queued messages from local outbox.
        for (pending in offlinePending) {
            result.add(pending.copy(key = uniqueKey("offline_${pending.clientMsgId}")))
        }

        return result
    }

    fun buildInterruptedSummary(state: ThreadState): ThreadInterruptedSummary {
        val confirmedSe = state.sideEffects.filter { it.state == SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name }
        val uncertainSe = state.sideEffects.filter {
            it.state == SideEffectState.SIDE_EFFECT_STATE_UNCERTAIN.name ||
                it.state == SideEffectState.SIDE_EFFECT_STATE_PLANNED.name ||
                it.state == SideEffectState.SIDE_EFFECT_STATE_EXECUTING.name
        }
        val confirmedIdsOrTargets = confirmedSe.flatMap { listOf(it.id, it.target) }.toSet()
        val uncertainIdsOrTargets = uncertainSe.flatMap { listOf(it.id, it.target) }.toSet()

        val extraConfirmed = state.interrupted?.confirmed.orEmpty().filterNot { it in confirmedIdsOrTargets }
        val extraUncertain = state.interrupted?.uncertain.orEmpty().filterNot { it in uncertainIdsOrTargets }

        return ThreadInterruptedSummary(
            confirmedSideEffects = confirmedSe,
            confirmedLabels = extraConfirmed,
            uncertainSideEffects = uncertainSe,
            uncertainLabels = extraUncertain,
        )
    }

    fun isCoderBackend(backend: String): Boolean {
        val lower = backend.trim().lowercase()
        return lower == "claude_code" || lower == "codex" || lower.startsWith("acp")
    }

    fun decodeToolLog(tool: AgentToolState): String {
        val terminalText = if (tool.terminalOutputBase64.isNotBlank()) {
            runCatching {
                String(Base64.getDecoder().decode(tool.terminalOutputBase64), Charsets.UTF_8)
            }.getOrDefault("")
        } else {
            ""
        }
        return when {
            terminalText.isNotBlank() -> terminalText
            tool.outputSummary.isNotBlank() -> tool.outputSummary
            else -> ""
        }
    }
}
