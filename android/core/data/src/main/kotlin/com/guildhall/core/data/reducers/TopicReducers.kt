package com.guildhall.core.data.reducers

import com.guildhall.core.model.*
import com.guildhall.v1.ServerFrame

/**
 * Unified pure reducer dispatcher across all 9 canonical stream topics (ADR 0055, Dev Plan §2.7).
 */
object TopicReducers {
    fun initialState(kind: TopicKind, topic: String): TopicState = when (kind) {
        TopicKind.THREAD -> ThreadReducer.initial(topic)
        TopicKind.PROJECT -> ProjectReducer.initial(topic)
        TopicKind.ME -> MeReducer.initial()
        TopicKind.BUILDQ -> BuildqReducer.initial()
        TopicKind.JOB -> JobReducer.initial(topic)
        TopicKind.HUB -> HubReducer.initial()
        TopicKind.TEAM -> TeamReducer.initial()
        TopicKind.WALL -> WallReducer.initial()
        TopicKind.SIGNING -> SigningReducer.initial()
    }

    fun reduce(state: TopicState, frame: ServerFrame?): TopicState = when (state) {
        is ThreadState -> ThreadReducer.reduce(state, frame)
        is ProjectState -> ProjectReducer.reduce(state, frame)
        is MeState -> MeReducer.reduce(state, frame)
        is BuildqState -> BuildqReducer.reduce(state, frame)
        is JobState -> JobReducer.reduce(state, frame)
        is HubState -> HubReducer.reduce(state, frame)
        is TeamState -> TeamReducer.reduce(state, frame)
        is WallState -> WallReducer.reduce(state, frame)
        is SigningState -> SigningReducer.reduce(state, frame)
        else -> error("Unsupported TopicState: ${state::class}")
    }
}

/**
 * Derived Inbox view over the `me` topic state.
 */
data class InboxProjection(
    val unreadCount: Int,
    val notifications: List<NotificationRecord>,
    val routedAlerts: List<AlertRoutedRecord>,
    val pendingSignoffs: List<SignOffRequestRecord>,
) {
    companion object {
        fun from(me: MeState): InboxProjection = InboxProjection(
            unreadCount = me.unread,
            notifications = me.notifications,
            routedAlerts = me.routedAlerts,
            pendingSignoffs = me.signoffCards,
        )
    }
}

/**
 * Derived Kanban Board view over a `project:<id>` topic state.
 */
data class BoardProjection(
    val projectId: String,
    val columns: Map<String, List<BacklogItemRecord>>,
) {
    companion object {
        fun from(project: ProjectState): BoardProjection {
            val grouped = project.backlog
                .filter { it.card != null }
                .groupBy { it.card!!.column }
                .mapValues { (_, items) -> items.sortedBy { it.card!!.sortKey } }
            return BoardProjection(
                projectId = project.project?.id.orEmpty(),
                columns = grouped,
            )
        }
    }
}
