package com.guildhall.core.data.reducers

import com.guildhall.core.model.*
import com.guildhall.v1.*
import com.guildhall.v1.JobState as ProtoJobState
import java.util.Base64

internal fun upsertThread(list: List<ThreadRecord>, rec: ThreadRecord): List<ThreadRecord> {
    val idx = list.indexOfFirst { it.id == rec.id }
    return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
}

/**
 * Pure immutable reducer for `project:<id>` (board, backlog, daily log, threads list)
 * matching `backend/internal/stream/reducers/project.go`.
 */
object ProjectReducer {
    fun initial(topic: String): ProjectState = ProjectState(topic = topic)

    fun reduce(prev: ProjectState, frame: ServerFrame?): ProjectState {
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
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.PROJECT),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun ProjectState.withBase(b: BaseState): ProjectState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceSnapshot(prev: ProjectState, snap: Snapshot): ProjectState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.PROJECT)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.PROJECT || !snap.hasProject()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.project
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        return ProjectState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            project = if (data.hasProject()) ProtoMappers.project(data.project) else null,
            threads = data.threadsList.mapNotNull(ProtoMappers::thread),
            backlog = data.backlogList.map(ProtoMappers::backlogItem),
            dailyLog = data.dailyLogList.map(ProtoMappers::dailyLogEntry),
            metadataOnly = data.metadataOnly,
        )
    }

    private fun reduceEvent(prev: ProjectState, ev: Event): ProjectState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.PROJECT)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.THREAD_UPDATED -> {
                if (ev.threadUpdated.hasThread()) {
                    next = next.copy(threads = upsertThread(next.threads, ProtoMappers.thread(ev.threadUpdated.thread)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.THREAD_RENAMED -> {
                if (ev.threadRenamed.hasThread()) {
                    next = next.copy(threads = upsertThread(next.threads, ProtoMappers.thread(ev.threadRenamed.thread)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.THREAD_STATUS -> {
                if (ev.threadStatus.hasThread()) {
                    next = next.copy(threads = upsertThread(next.threads, ProtoMappers.thread(ev.threadStatus.thread)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.THREAD_MOVED_TO_PROJECT -> {
                if (ev.threadMovedToProject.hasThread()) {
                    val t = ProtoMappers.thread(ev.threadMovedToProject.thread)!!
                    val threads = if (next.project != null && t.projectId != next.project!!.id) {
                        next.threads.filterNot { it.id == t.id }
                    } else {
                        upsertThread(next.threads, t)
                    }
                    next = next.copy(threads = threads)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BACKLOG_UPDATED -> {
                if (ev.backlogUpdated.hasItem()) {
                    val rec = ProtoMappers.backlogItem(ev.backlogUpdated.item)
                    val idx = next.backlog.indexOfFirst { it.id == rec.id }
                    val backlog = if (idx >= 0) {
                        next.backlog.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.backlog + rec
                    }
                    next = next.copy(backlog = backlog)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BOARD_CARD_MOVED -> {
                if (ev.boardCardMoved.hasCard()) {
                    val card = ProtoMappers.boardCard(ev.boardCardMoved.card)!!
                    val backlog = next.backlog.map { item ->
                        if (item.id == card.backlogItemId) item.copy(card = card) else item
                    }
                    next = next.copy(backlog = backlog)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DAILYLOG_ADDED -> {
                if (ev.dailylogAdded.hasEntry()) {
                    val rec = ProtoMappers.dailyLogEntry(ev.dailylogAdded.entry)
                    val idx = next.dailyLog.indexOfFirst { it.id == rec.id }
                    val daily = if (idx >= 0) {
                        next.dailyLog.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.dailyLog + rec
                    }
                    next = next.copy(dailyLog = daily)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }
}

/**
 * Pure immutable reducer for `me` (inbox notifications, my jobs, settings, privacy, signoff cards)
 * matching `backend/internal/stream/reducers/me.go`.
 */
object MeReducer {
    fun initial(): MeState = MeState(topic = StreamTopic.ME)

    fun reduce(prev: MeState, frame: ServerFrame?): MeState {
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
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.ME),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun MeState.withBase(b: BaseState): MeState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceSnapshot(prev: MeState, snap: Snapshot): MeState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.ME)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.ME || !snap.hasMe()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.me
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        return MeState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            member = if (data.hasMember()) ProtoMappers.member(data.member) else null,
            notifications = data.notificationsList.map(ProtoMappers::notification),
            unread = data.unread,
            myJobs = data.myJobsList.map(ProtoMappers::buildJob),
            settings = data.settingsList.map(ProtoMappers::setting),
            privacy = if (data.hasPrivacy()) ProtoMappers.privacy(data.privacy) else null,
            signoffCards = data.signoffCardsList.map(ProtoMappers::signOff),
            pendingTransfer = if (data.hasPendingTransfer()) ProtoMappers.ownershipTransfer(data.pendingTransfer) else null,
        )
    }

    private fun upsertNotification(state: MeState, rec: NotificationRecord): MeState {
        val unreadState = NotificationState.NOTIFICATION_STATE_UNREAD.name
        val idx = state.notifications.indexOfFirst { it.id == rec.id }
        if (idx >= 0) {
            val wasUnread = state.notifications[idx].state == unreadState
            val isUnread = rec.state == unreadState
            val updated = state.notifications.toMutableList().apply { this[idx] = rec }
            val unread = when {
                wasUnread && !isUnread && state.unread > 0 -> state.unread - 1
                !wasUnread && isUnread -> state.unread + 1
                else -> state.unread
            }
            return state.copy(notifications = updated, unread = unread)
        }
        val unread = if (rec.state == unreadState) state.unread + 1 else state.unread
        return state.copy(notifications = state.notifications + rec, unread = unread)
    }

    private fun reduceEvent(prev: MeState, ev: Event): MeState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.ME)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.PRIVACY_NOTICE_PUBLISHED -> {
                val cur = next.privacy ?: PrivacyRecord()
                val version = ev.privacyNoticePublished.version
                next = next.copy(
                    privacy = cur.copy(currentVersion = version, needsAck = cur.ackedVersion < version),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.PRIVACY_ACKED -> {
                val p = ev.privacyAcked
                if (next.member == null || p.memberId.isEmpty() || p.memberId == next.member!!.id) {
                    val cur = next.privacy ?: PrivacyRecord()
                    val acked = maxOf(cur.ackedVersion, p.version)
                    next = next.copy(
                        privacy = cur.copy(ackedVersion = acked, needsAck = acked < cur.currentVersion),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_ROUTED -> {
                val p = ev.alertRouted
                val rec = AlertRoutedRecord(alertId = p.alertId, escalationLevel = p.escalationLevel)
                val idx = next.routedAlerts.indexOfFirst { it.alertId == rec.alertId }
                val alerts = if (idx >= 0) {
                    next.routedAlerts.toMutableList().apply { this[idx] = rec }
                } else {
                    next.routedAlerts + rec
                }
                next = next.copy(routedAlerts = alerts, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DIAGNOSTICS_CHANGED -> {
                next = next.copy(
                    diagnosticsCount = ev.diagnosticsChanged.count,
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.SIGNING_CARD -> {
                if (ev.signingCard.hasRequest()) {
                    next = next.copy(signoffCards = upsertSignOff(next.signoffCards, ProtoMappers.signOff(ev.signingCard.request)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.RELEASE_SIGNOFF_REQUESTED -> {
                if (ev.releaseSignoffRequested.hasRequest()) {
                    next = next.copy(signoffCards = upsertSignOff(next.signoffCards, ProtoMappers.signOff(ev.releaseSignoffRequested.request)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.RELEASE_SIGNOFF_UPDATED -> {
                if (ev.releaseSignoffUpdated.hasRequest()) {
                    next = next.copy(signoffCards = upsertSignOff(next.signoffCards, ProtoMappers.signOff(ev.releaseSignoffUpdated.request)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.NOTIFICATION_ADDED -> {
                if (ev.notificationAdded.hasNotification()) {
                    next = upsertNotification(next, ProtoMappers.notification(ev.notificationAdded.notification))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.NOTIFICATION_UPDATED -> {
                if (ev.notificationUpdated.hasNotification()) {
                    next = upsertNotification(next, ProtoMappers.notification(ev.notificationUpdated.notification))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.FLAGS_CHANGED -> {
                next = next.copy(
                    featureFlags = ev.flagsChanged.flagsMap.toMap(),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.ROLE_GRANTED -> {
                if (ev.roleGranted.hasGrant()) {
                    val grant = ProtoMappers.roleGrant(ev.roleGranted.grant)
                    val key = ProtoMappers.roleGrantKey(grant)
                    val member = next.member?.let { m ->
                        val idx = m.roles.indexOfFirst { ProtoMappers.roleGrantKey(it) == key }
                        val roles = if (idx >= 0) m.roles.toMutableList().apply { this[idx] = grant } else m.roles + grant
                        m.copy(roles = roles)
                    }
                    next = next.copy(member = member, needsMemberRefresh = true)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ROLE_REVOKED -> {
                if (ev.roleRevoked.hasGrant()) {
                    val key = ProtoMappers.roleGrantKey(ProtoMappers.roleGrant(ev.roleRevoked.grant))
                    val member = next.member?.let { m ->
                        m.copy(roles = m.roles.filterNot { ProtoMappers.roleGrantKey(it) == key })
                    }
                    next = next.copy(member = member, needsMemberRefresh = true)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.OWNERSHIP_TRANSFER_STARTED -> {
                val tr = if (ev.ownershipTransferStarted.hasTransfer()) {
                    ProtoMappers.ownershipTransfer(ev.ownershipTransferStarted.transfer)
                } else null
                next = next.copy(pendingTransfer = tr, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.OWNERSHIP_TRANSFERRED -> {
                val tr = if (ev.ownershipTransferred.hasTransfer()) {
                    ProtoMappers.ownershipTransfer(ev.ownershipTransferred.transfer)
                } else null
                val member = next.member?.let { m ->
                    when {
                        tr?.to?.memberId == m.id -> m.copy(isOwner = true)
                        tr?.from?.memberId == m.id -> m.copy(isOwner = false)
                        else -> m
                    }
                }
                next = next.copy(pendingTransfer = tr, member = member, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SETTING_CHANGED -> {
                val sc = ev.settingChanged
                val scope = sc.scope.name
                val idx = next.settings.indexOfFirst { it.key == sc.key && it.scope == scope }
                val updated = if (idx >= 0) {
                    next.settings.toMutableList().apply {
                        this[idx] = this[idx].copy(
                            valueJson = sc.newJson,
                            isSet = true,
                            version = sc.version,
                            updatedBy = sc.by,
                            updatedAt = ev.at,
                        )
                    }
                } else {
                    next.settings + SettingRecord(
                        key = sc.key,
                        scope = scope,
                        valueJson = sc.newJson,
                        isSet = true,
                        version = sc.version,
                        updatedBy = sc.by,
                        updatedAt = ev.at,
                    )
                }
                next = next.copy(settings = updated, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_QUEUED -> {
                next = applyMyJob(next, ev.buildJobQueued, "build.job.queued")
            }
            Event.PayloadCase.BUILD_JOB_POSITION -> {
                next = applyMyJob(next, ev.buildJobPosition, "build.job.position")
            }
            Event.PayloadCase.BUILD_JOB_STARTED -> {
                next = applyMyJob(next, ev.buildJobStarted, "build.job.started")
            }
            Event.PayloadCase.BUILD_JOB_PROGRESS -> {
                next = applyMyJob(next, ev.buildJobProgress, "build.job.progress")
            }
            Event.PayloadCase.BUILD_JOB_ENDED -> {
                next = applyMyJob(next, ev.buildJobEnded, "build.job.ended")
            }
            Event.PayloadCase.BUILD_JOB_ROUTED -> {
                val p = ev.buildJobRouted
                val jobs = next.myJobs.map { j ->
                    if (j.id == p.jobId) ProtoMappers.applyBuildJobRouted(j, p) else j
                }
                next = next.copy(myJobs = jobs, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.THREAD_UPDATED -> {
                if (ev.threadUpdated.hasThread()) {
                    next = next.copy(myThreads = upsertThread(next.myThreads, ProtoMappers.thread(ev.threadUpdated.thread)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }

    private fun applyMyJob(state: MeState, p: BuildJobPayload, kind: String): MeState {
        val existing = if (p.hasJob()) state.myJobs.firstOrNull { it.id == p.job.id } else null
        val rec = ProtoMappers.applyBuildJobPayload(existing, p, kind)
        return state.copy(myJobs = upsertJob(state.myJobs, rec), lastOutcome = ReduceOutcome.APPLIED)
    }
}

/**
 * Pure immutable reducer for `buildq` matching `backend/internal/stream/reducers/buildq.go`.
 */
object BuildqReducer {
    fun initial(): BuildqState = BuildqState(topic = StreamTopic.BUILDQ)

    fun reduce(prev: BuildqState, frame: ServerFrame?): BuildqState {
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
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.BUILDQ),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun BuildqState.withBase(b: BaseState): BuildqState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun countActiveQueued(jobs: List<BuildJobRecord>): Int = jobs.count {
        it.state == ProtoJobState.JOB_STATE_QUEUED.name ||
            it.state == ProtoJobState.JOB_STATE_HELD.name ||
            it.state == ProtoJobState.JOB_STATE_PREPARING.name
    }

    private fun reduceSnapshot(prev: BuildqState, snap: Snapshot): BuildqState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.BUILDQ)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.BUILDQ || !snap.hasBuildq()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.buildq
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        return BuildqState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            jobs = data.jobsList.map(ProtoMappers::buildJob),
            status = if (data.hasStatus()) ProtoMappers.queueStatus(data.status) else null,
        )
    }

    private fun reduceEvent(prev: BuildqState, ev: Event): BuildqState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.BUILDQ)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.BUILDQ_CHANGED -> {
                val p = ev.buildqChanged
                next = next.copy(
                    jobs = p.jobsList.map(ProtoMappers::buildJob),
                    status = if (p.hasStatus()) ProtoMappers.queueStatus(p.status) else next.status,
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_ROUTED -> {
                val p = ev.buildJobRouted
                val jobs = next.jobs.map { j ->
                    if (j.id == p.jobId) ProtoMappers.applyBuildJobRouted(j, p) else j
                }
                next = next.copy(jobs = jobs, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_MANUAL_WINDOW -> {
                val mw = if (ev.buildJobManualWindow.hasManualWindow()) {
                    ProtoMappers.manualWindow(ev.buildJobManualWindow.manualWindow)
                } else null
                val st = (next.status ?: QueueStatusState()).copy(manualWindow = mw)
                next = next.copy(status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_QUEUED -> {
                val p = ev.buildJobQueued
                val existing = if (p.hasJob()) next.jobs.firstOrNull { it.id == p.job.id } else null
                val jobs = upsertJob(next.jobs, ProtoMappers.applyBuildJobPayload(existing, p, "build.job.queued"))
                val st = (next.status ?: QueueStatusState()).copy(length = countActiveQueued(jobs))
                next = next.copy(jobs = jobs, status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_POSITION -> {
                val p = ev.buildJobPosition
                val existing = if (p.hasJob()) next.jobs.firstOrNull { it.id == p.job.id } else null
                val jobs = upsertJob(next.jobs, ProtoMappers.applyBuildJobPayload(existing, p, "build.job.position"))
                val st = (next.status ?: QueueStatusState()).copy(length = countActiveQueued(jobs))
                next = next.copy(jobs = jobs, status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_STARTED -> {
                val p = ev.buildJobStarted
                val existing = if (p.hasJob()) next.jobs.firstOrNull { it.id == p.job.id } else null
                val rec = ProtoMappers.applyBuildJobPayload(existing, p, "build.job.started")
                val jobs = upsertJob(next.jobs, rec)
                val st = (next.status ?: QueueStatusState()).copy(
                    runningJobId = rec.id,
                    length = countActiveQueued(jobs),
                )
                next = next.copy(jobs = jobs, status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_PROGRESS -> {
                val p = ev.buildJobProgress
                val existing = if (p.hasJob()) next.jobs.firstOrNull { it.id == p.job.id } else null
                val jobs = upsertJob(next.jobs, ProtoMappers.applyBuildJobPayload(existing, p, "build.job.progress"))
                next = next.copy(jobs = jobs, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.BUILD_JOB_ENDED -> {
                val p = ev.buildJobEnded
                val existing = if (p.hasJob()) next.jobs.firstOrNull { it.id == p.job.id } else null
                val rec = ProtoMappers.applyBuildJobPayload(existing, p, "build.job.ended")
                val jobs = upsertJob(next.jobs, rec)
                val baseSt = next.status ?: QueueStatusState()
                val st = baseSt.copy(
                    runningJobId = if (baseSt.runningJobId == rec.id) "" else baseSt.runningJobId,
                    length = countActiveQueued(jobs),
                )
                next = next.copy(jobs = jobs, status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }
}

/**
 * Pure immutable reducer for `job:<id>` matching `backend/internal/stream/reducers/job.go`.
 */
object JobReducer {
    fun initial(topic: String): JobState = JobState(topic = topic)

    fun reduce(prev: JobState, frame: ServerFrame?): JobState {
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
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.JOB),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun JobState.withBase(b: BaseState): JobState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceSnapshot(prev: JobState, snap: Snapshot): JobState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.JOB)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.JOB || !snap.hasJob()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.job
        val raw = data.logTail.toByteArray()
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        return JobState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            job = if (data.hasJob()) ProtoMappers.buildJob(data.job) else null,
            logTailBase64 = Base64.getEncoder().encodeToString(raw),
            logOffset = data.logOffset,
            logNextOffset = data.logOffset + raw.size.toLong(),
        )
    }

    private fun reduceEvent(prev: JobState, ev: Event): JobState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.JOB)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.JOB_LOG -> {
                val p = ev.jobLog
                val chunk = p.data.toByteArray()
                val offset = p.offset
                var existing = if (next.logTailBase64.isEmpty()) {
                    ByteArray(0)
                } else {
                    Base64.getDecoder().decode(next.logTailBase64)
                }
                var logOffset = next.logOffset
                var logNextOffset = next.logNextOffset

                if (existing.isEmpty() && logNextOffset == 0L) {
                    logOffset = offset
                    existing += chunk
                    logNextOffset = offset + chunk.size.toLong()
                } else if (offset == logNextOffset) {
                    existing += chunk
                    logNextOffset = offset + chunk.size.toLong()
                } else if (offset < logNextOffset) {
                    val overlap = logNextOffset - offset
                    if (overlap < chunk.size.toLong()) {
                        existing += chunk.copyOfRange(overlap.toInt(), chunk.size)
                        logNextOffset = offset + chunk.size.toLong()
                    }
                } else {
                    existing += chunk
                    logNextOffset = offset + chunk.size.toLong()
                }
                next = next.copy(
                    logTailBase64 = Base64.getEncoder().encodeToString(existing),
                    logOffset = logOffset,
                    logNextOffset = logNextOffset,
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_QUEUED -> {
                next = next.copy(
                    job = ProtoMappers.applyBuildJobPayload(next.job, ev.buildJobQueued, "build.job.queued"),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_POSITION -> {
                next = next.copy(
                    job = ProtoMappers.applyBuildJobPayload(next.job, ev.buildJobPosition, "build.job.position"),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_STARTED -> {
                next = next.copy(
                    job = ProtoMappers.applyBuildJobPayload(next.job, ev.buildJobStarted, "build.job.started"),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_PROGRESS -> {
                next = next.copy(
                    job = ProtoMappers.applyBuildJobPayload(next.job, ev.buildJobProgress, "build.job.progress"),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_ENDED -> {
                next = next.copy(
                    job = ProtoMappers.applyBuildJobPayload(next.job, ev.buildJobEnded, "build.job.ended"),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.BUILD_JOB_ROUTED -> {
                val updated = next.job?.let { ProtoMappers.applyBuildJobRouted(it, ev.buildJobRouted) }
                next = next.copy(job = updated, lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }
}
