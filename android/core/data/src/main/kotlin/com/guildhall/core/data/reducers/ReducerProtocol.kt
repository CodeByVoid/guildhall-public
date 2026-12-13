package com.guildhall.core.data.reducers

import com.guildhall.core.model.BaseState
import com.guildhall.core.model.ReduceOutcome
import com.guildhall.core.model.TopicKind
import com.guildhall.core.model.TopicState
import com.guildhall.v1.Batch
import com.guildhall.v1.Event
import com.guildhall.v1.Resync

/**
 * Shared stream protocol sequencing, duplicate, gap, and resync rules matching
 * `backend/internal/stream/reducers/protocol.go` (Dev Plan §2.4, §2.7, ADR 0055).
 */
internal object ReducerProtocol {
    fun checkTopicMatch(currentTopic: String, incomingTopic: String, kind: TopicKind): Boolean {
        if (incomingTopic.isEmpty()) return false
        val inKind = TopicKind.of(incomingTopic) ?: return false
        if (inKind != kind) return false
        if (currentTopic.isEmpty()) return true
        return currentTopic == incomingTopic
    }

    data class GateResult(
        val proceed: Boolean,
        val base: BaseState,
    )

    fun eventGate(prev: BaseState, ev: Event?, kind: TopicKind): GateResult {
        if (ev == null || !checkTopicMatch(prev.topic, ev.topic, kind)) {
            return GateResult(false, prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC))
        }
        val seq = ev.seq
        if (seq <= 0L) {
            return GateResult(false, prev.copy(lastOutcome = ReduceOutcome.IGNORED))
        }
        if (prev.needsResync && prev.resyncReason != "gap") {
            return GateResult(false, prev.copy(lastOutcome = ReduceOutcome.AWAITING_RESYNC))
        }
        if (seq <= prev.lastSeq) {
            return GateResult(false, prev.copy(lastOutcome = ReduceOutcome.DUPLICATE))
        }
        if (seq != prev.lastSeq + 1L) {
            return GateResult(
                proceed = false,
                base = prev.copy(
                    needsResync = true,
                    resyncReason = "gap",
                    resyncFromSeq = prev.lastSeq,
                    lastOutcome = ReduceOutcome.GAP,
                ),
            )
        }
        return GateResult(
            proceed = true,
            base = prev.copy(
                topic = prev.topic.ifEmpty { ev.topic },
                lastSeq = seq,
                needsResync = false,
                resyncReason = "",
                resyncFromSeq = 0L,
            ),
        )
    }

    fun applyResyncFrame(prev: BaseState, resync: Resync?, kind: TopicKind): BaseState {
        if (resync == null || !checkTopicMatch(prev.topic, resync.topic, kind)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        val reason = resync.reason.ifEmpty { "resync" }
        return prev.copy(
            topic = prev.topic.ifEmpty { resync.topic },
            needsResync = true,
            resyncReason = reason,
            resyncFromSeq = 0L,
            lastOutcome = ReduceOutcome.RESYNC,
        )
    }

    fun resetForSnapshot(topic: String, seq: Long): BaseState = BaseState(
        topic = topic,
        lastSeq = seq,
        hasSnapshot = true,
        needsResync = false,
        resyncReason = "",
        resyncFromSeq = 0L,
        lastOutcome = ReduceOutcome.SNAPSHOT,
    )

    fun <S : TopicState> reduceBatch(
        state: S,
        batch: Batch?,
        applyOne: (S, Event) -> S,
    ): S {
        if (batch == null || batch.eventsCount == 0) return state
        var cur = state
        for (ev in batch.eventsList) {
            cur = applyOne(cur, ev)
            if (cur.lastOutcome == ReduceOutcome.GAP || cur.lastOutcome == ReduceOutcome.AWAITING_RESYNC) {
                break
            }
        }
        return cur
    }
}

internal fun TopicState.baseState(): BaseState = BaseState(
    topic = topic,
    lastSeq = lastSeq,
    hasSnapshot = hasSnapshot,
    needsResync = needsResync,
    resyncReason = resyncReason,
    resyncFromSeq = resyncFromSeq,
    lastOutcome = lastOutcome,
)
