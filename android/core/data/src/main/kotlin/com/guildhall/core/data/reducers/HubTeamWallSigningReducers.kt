package com.guildhall.core.data.reducers

import com.guildhall.core.model.*
import com.guildhall.v1.*

/**
 * Pure immutable reducer for `hub` and connection-wide `HubStatus` frames
 * matching `backend/internal/stream/reducers/hub.go`.
 */
object HubReducer {
    fun initial(): HubState = HubState(topic = StreamTopic.HUB)

    fun degradedPriority(kind: String): Int = when (kind) {
        DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name -> 1
        DegradedKind.DEGRADED_KIND_ON_BATTERY.name -> 2
        DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name -> 3
        DegradedKind.DEGRADED_KIND_DISK_LOW.name -> 4
        DegradedKind.DEGRADED_KIND_QUEUE_PAUSED.name -> 5
        DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name -> 6
        else -> 99
    }

    fun sortDegradedKinds(kinds: List<String>): List<String> = kinds
        .asSequence()
        .filter { it.isNotEmpty() && it != DegradedKind.DEGRADED_KIND_UNSPECIFIED.name }
        .distinct()
        .sortedWith(compareBy<String>({ degradedPriority(it) }, { it }))
        .toList()

    fun deriveHeaderIndicator(status: HubStatusState?): HeaderIndicatorState {
        if (status == null || status.degraded.isEmpty()) {
            return HeaderIndicatorState(
                visible = false,
                primaryKind = "",
                extraCount = 0,
                affectsMe = if (status != null) sortDegradedKinds(status.affectsMe) else emptyList(),
            )
        }
        val sorted = sortDegradedKinds(status.degraded.map { it.kind })
        if (sorted.isEmpty()) {
            return HeaderIndicatorState(
                visible = false,
                primaryKind = "",
                extraCount = 0,
                affectsMe = sortDegradedKinds(status.affectsMe),
            )
        }
        return HeaderIndicatorState(
            visible = true,
            primaryKind = sorted.first(),
            extraCount = sorted.size - 1,
            affectsMe = sortDegradedKinds(status.affectsMe),
        )
    }

    fun reduce(prev: HubState, frame: ServerFrame?): HubState {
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
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.HUB),
            )
            ServerFrame.FrameCase.HUB_STATUS -> {
                if (!frame.hasHubStatus()) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    val status = ProtoMappers.hubStatus(frame.hubStatus)
                    prev.copy(
                        status = status,
                        headerIndicator = deriveHeaderIndicator(status),
                        onDuty = status?.onDuty ?: prev.onDuty,
                        lastOutcome = ReduceOutcome.HUB_STATUS,
                    )
                }
            }
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun HubState.withBase(b: BaseState): HubState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceSnapshot(prev: HubState, snap: Snapshot): HubState {
        if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.HUB)) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
        }
        if (snap.stateCase != Snapshot.StateCase.HUB || !snap.hasHub()) {
            return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
        val data = snap.hub
        val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
        val status = if (data.hasStatus()) ProtoMappers.hubStatus(data.status) else null
        val nodes = data.nodesList.map(ProtoMappers::buildNode)
        return HubState(
            topic = base.topic,
            lastSeq = base.lastSeq,
            hasSnapshot = base.hasSnapshot,
            needsResync = base.needsResync,
            resyncReason = base.resyncReason,
            resyncFromSeq = base.resyncFromSeq,
            lastOutcome = base.lastOutcome,
            status = status,
            headerIndicator = deriveHeaderIndicator(status),
            openAlerts = data.openAlertsList.map(ProtoMappers::alert),
            onDuty = if (data.hasOnDuty()) ProtoMappers.onDutyNow(data.onDuty) else null,
            nodes = nodes,
            nodesCount = nodes.size,
            pendingTwoPerson = data.pendingTwoPersonList.map(ProtoMappers::twoPerson),
        )
    }

    private fun recomputeAlertCounts(alerts: List<AlertRecord>): AlertCountsState {
        var open = 0
        var critical = 0
        var warning = 0
        var info = 0
        var unacked = 0
        for (a in alerts) {
            if (a.state == AlertState.ALERT_STATE_RESOLVED.name) continue
            open++
            when (a.severity) {
                AlertSeverity.ALERT_SEVERITY_CRITICAL.name -> critical++
                AlertSeverity.ALERT_SEVERITY_WARNING.name -> warning++
                AlertSeverity.ALERT_SEVERITY_INFO.name -> info++
            }
            if (a.state == AlertState.ALERT_STATE_OPEN.name) unacked++
        }
        return AlertCountsState(open, critical, warning, info, unacked)
    }

    private fun applyAlertCounts(state: HubState, counts: AlertCounts?, hasCounts: Boolean): HubState {
        val status = state.status ?: HubStatusState()
        val resolvedCounts = if (hasCounts && counts != null) {
            ProtoMappers.alertCounts(counts)
        } else {
            recomputeAlertCounts(state.openAlerts)
        }
        return state.copy(status = status.copy(alerts = resolvedCounts))
    }

    private fun upsertAlert(list: List<AlertRecord>, rec: AlertRecord): List<AlertRecord> {
        val idx = list.indexOfFirst { it.id == rec.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun upsertTwoPerson(list: List<TwoPersonRequestRecord>, rec: TwoPersonRequestRecord): List<TwoPersonRequestRecord> {
        val idx = list.indexOfFirst { it.id == rec.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun isTwoPersonPending(state: String): Boolean =
        state == TwoPersonState.TWO_PERSON_STATE_PENDING.name ||
            state == TwoPersonState.TWO_PERSON_STATE_SOLO_DELAYED.name

    private fun upsertMember(list: List<MemberRecord>, rec: MemberRecord): List<MemberRecord> {
        val idx = list.indexOfFirst { it.id == rec.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun upsertTest(list: List<TestRecord>, p: TestPayload): List<TestRecord> {
        val rec = TestRecord(
            testId = p.testId,
            kind = p.kind,
            subjectId = p.subjectId,
            result = if (p.hasResult()) ProtoMappers.testResult(p.result) else null,
        )
        val idx = list.indexOfFirst { it.testId == rec.testId }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun applyHandover(state: HubState, p: HandoverPayload, completed: Boolean): HubState {
        val list = state.handovers.toMutableList()
        val idx = list.indexOfFirst { it.handoverId == p.handoverId }
        var rec = if (idx >= 0) {
            val cur = list[idx]
            cur.copy(
                memberId = p.memberId.ifEmpty { cur.memberId },
                openItems = p.openItems,
                completed = if (completed) true else cur.completed,
            )
        } else {
            HandoverRecord(
                handoverId = p.handoverId,
                memberId = p.memberId,
                openItems = p.openItems,
                completed = completed,
            )
        }
        if (p.hasItem()) {
            val item = ProtoMappers.handoverItem(p.item)
            val iIdx = rec.items.indexOfFirst { it.id == item.id }
            val items = if (iIdx >= 0) rec.items.toMutableList().apply { this[iIdx] = item } else rec.items + item
            rec = rec.copy(items = items)
        }
        if (idx >= 0) list[idx] = rec else list.add(rec)
        return state.copy(handovers = list)
    }

    private fun upsertDevAccount(list: List<DeveloperAccountRecord>, rec: DeveloperAccountRecord): List<DeveloperAccountRecord> {
        val idx = list.indexOfFirst { it.id == rec.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun upsertChecklist(list: List<ChecklistRunRecord>, rec: ChecklistRunRecord): List<ChecklistRunRecord> {
        val idx = list.indexOfFirst { it.id == rec.id }
        return if (idx >= 0) list.toMutableList().apply { this[idx] = rec } else list + rec
    }

    private fun reduceEvent(prev: HubState, ev: Event): HubState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.HUB)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)

        when (ev.payloadCase) {
            Event.PayloadCase.HUB_PROFILE -> {
                if (ev.hubProfile.hasProfile()) {
                    val status = (next.status ?: HubStatusState()).copy(
                        profile = ProtoMappers.hubProfile(ev.hubProfile.profile),
                    )
                    next = next.copy(status = status)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.HUB_GUARD -> {
                val p = ev.hubGuard
                next = next.copy(
                    guards = next.guards + (p.guard to HubGuardState(p.guard, p.level, p.detail)),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.HUB_WINDOW -> {
                val p = ev.hubWindow
                val st = next.status ?: HubStatusState()
                var win = if (p.hasWindow()) ProtoMappers.windowStatus(p.window) else st.window
                if (win != null) {
                    win = win.copy(
                        manualBy = if (p.manualBy.isNotEmpty()) p.manualBy else win.manualBy,
                        manualAt = if (p.hasManualAt()) p.manualAt else win.manualAt,
                    )
                }
                val updatedStatus = st.copy(window = win)
                next = next.copy(
                    status = updatedStatus,
                    headerIndicator = deriveHeaderIndicator(updatedStatus),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.NODE_STATE -> {
                if (ev.nodeState.hasNode()) {
                    val rec = ProtoMappers.buildNode(ev.nodeState.node)
                    val idx = next.nodes.indexOfFirst { it.id == rec.id }
                    val nodes = if (idx >= 0) next.nodes.toMutableList().apply { this[idx] = rec } else next.nodes + rec
                    next = next.copy(nodes = nodes, nodesCount = nodes.size)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.NODES_CHANGED -> {
                next = next.copy(nodesCount = ev.nodesChanged.count, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SCHEDULE_MISSED -> {
                if (ev.scheduleMissed.hasJob()) {
                    val j = ev.scheduleMissed.job
                    val rec = MissedJobRefState(j.job, j.dueAt, j.reason)
                    val idx = next.missedSchedules.indexOfFirst { it.job == rec.job && it.dueAt == rec.dueAt }
                    val list = if (idx >= 0) {
                        next.missedSchedules.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.missedSchedules + rec
                    }
                    next = next.copy(missedSchedules = list)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_RAISED -> {
                val p = ev.alertRaised
                if (p.hasAlert()) next = next.copy(openAlerts = upsertAlert(next.openAlerts, ProtoMappers.alert(p.alert)))
                next = applyAlertCounts(next, p.openCounts, p.hasOpenCounts()).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_ACKED -> {
                val p = ev.alertAcked
                if (p.hasAlert()) next = next.copy(openAlerts = upsertAlert(next.openAlerts, ProtoMappers.alert(p.alert)))
                next = applyAlertCounts(next, p.openCounts, p.hasOpenCounts()).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_ASSIGNED -> {
                val p = ev.alertAssigned
                if (p.hasAlert()) next = next.copy(openAlerts = upsertAlert(next.openAlerts, ProtoMappers.alert(p.alert)))
                next = applyAlertCounts(next, p.openCounts, p.hasOpenCounts()).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_RESOLVED -> {
                val p = ev.alertResolved
                if (p.hasAlert()) next = next.copy(openAlerts = next.openAlerts.filterNot { it.id == p.alert.id })
                next = applyAlertCounts(next, p.openCounts, p.hasOpenCounts()).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ALERT_CLEARED -> {
                val p = ev.alertCleared
                if (p.hasAlert()) next = next.copy(openAlerts = next.openAlerts.filterNot { it.id == p.alert.id })
                next = applyAlertCounts(next, p.openCounts, p.hasOpenCounts()).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ONDUTY_CHANGED -> {
                val od = if (ev.ondutyChanged.hasOnDuty()) ProtoMappers.onDutyNow(ev.ondutyChanged.onDuty) else null
                val st = (next.status ?: HubStatusState()).copy(onDuty = od)
                next = next.copy(onDuty = od, status = st, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.MEMBER_PROVISIONED -> {
                if (ev.memberProvisioned.hasMember()) {
                    next = next.copy(members = upsertMember(next.members, ProtoMappers.member(ev.memberProvisioned.member)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.MEMBER_ACTIVATED -> {
                if (ev.memberActivated.hasMember()) {
                    next = next.copy(members = upsertMember(next.members, ProtoMappers.member(ev.memberActivated.member)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.MEMBER_DEACTIVATED -> {
                if (ev.memberDeactivated.hasMember()) {
                    next = next.copy(members = upsertMember(next.members, ProtoMappers.member(ev.memberDeactivated.member)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.MEMBER_REACTIVATED -> {
                if (ev.memberReactivated.hasMember()) {
                    next = next.copy(members = upsertMember(next.members, ProtoMappers.member(ev.memberReactivated.member)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.MEMBER_UPDATED -> {
                if (ev.memberUpdated.hasMember()) {
                    next = next.copy(members = upsertMember(next.members, ProtoMappers.member(ev.memberUpdated.member)!!))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ROLE_GRANTED -> {
                if (ev.roleGranted.hasGrant()) {
                    val grant = ProtoMappers.roleGrant(ev.roleGranted.grant)
                    val key = ProtoMappers.roleGrantKey(grant)
                    val rIdx = next.roles.indexOfFirst { ProtoMappers.roleGrantKey(it) == key }
                    val roles = if (rIdx >= 0) next.roles.toMutableList().apply { this[rIdx] = grant } else next.roles + grant
                    val members = next.members.map { m ->
                        if (m.id == grant.memberId) {
                            val mIdx = m.roles.indexOfFirst { ProtoMappers.roleGrantKey(it) == key }
                            val mRoles = if (mIdx >= 0) m.roles.toMutableList().apply { this[mIdx] = grant } else m.roles + grant
                            m.copy(roles = mRoles)
                        } else m
                    }
                    next = next.copy(roles = roles, members = members)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.ROLE_REVOKED -> {
                if (ev.roleRevoked.hasGrant()) {
                    val grant = ProtoMappers.roleGrant(ev.roleRevoked.grant)
                    val key = ProtoMappers.roleGrantKey(grant)
                    val roles = next.roles.filterNot { ProtoMappers.roleGrantKey(it) == key }
                    val members = next.members.map { m ->
                        if (m.id == grant.memberId) {
                            m.copy(roles = m.roles.filterNot { ProtoMappers.roleGrantKey(it) == key })
                        } else m
                    }
                    next = next.copy(roles = roles, members = members)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.OWNERSHIP_TRANSFER_STARTED -> {
                val tr = if (ev.ownershipTransferStarted.hasTransfer()) {
                    ProtoMappers.ownershipTransfer(ev.ownershipTransferStarted.transfer)
                } else null
                next = next.copy(ownershipTransfer = tr, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.OWNERSHIP_TRANSFERRED -> {
                val tr = if (ev.ownershipTransferred.hasTransfer()) {
                    ProtoMappers.ownershipTransfer(ev.ownershipTransferred.transfer)
                } else null
                val members = if (tr != null) {
                    next.members.map { m ->
                        when {
                            tr.to?.memberId == m.id -> m.copy(isOwner = true)
                            tr.from?.memberId == m.id -> m.copy(isOwner = false)
                            else -> m
                        }
                    }
                } else next.members
                next = next.copy(ownershipTransfer = tr, members = members, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.HANDOVER_STARTED -> {
                next = applyHandover(next, ev.handoverStarted, false).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.HANDOVER_ITEM_RESOLVED -> {
                next = applyHandover(next, ev.handoverItemResolved, false).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.HANDOVER_COMPLETED -> {
                next = applyHandover(next, ev.handoverCompleted, true).copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.TWOPERSON_REQUESTED -> {
                if (ev.twopersonRequested.hasRequest()) {
                    next = next.copy(
                        pendingTwoPerson = upsertTwoPerson(next.pendingTwoPerson, ProtoMappers.twoPerson(ev.twopersonRequested.request)),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.TWOPERSON_CONFIRMED -> {
                if (ev.twopersonConfirmed.hasRequest()) {
                    val rec = ProtoMappers.twoPerson(ev.twopersonConfirmed.request)
                    val list = if (isTwoPersonPending(rec.state)) {
                        upsertTwoPerson(next.pendingTwoPerson, rec)
                    } else {
                        next.pendingTwoPerson.filterNot { it.id == rec.id }
                    }
                    next = next.copy(pendingTwoPerson = list)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.TWOPERSON_CANCELLED -> {
                if (ev.twopersonCancelled.hasRequest()) {
                    val id = ev.twopersonCancelled.request.id
                    next = next.copy(pendingTwoPerson = next.pendingTwoPerson.filterNot { it.id == id })
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.TWOPERSON_EXPIRED -> {
                if (ev.twopersonExpired.hasRequest()) {
                    val id = ev.twopersonExpired.request.id
                    next = next.copy(pendingTwoPerson = next.pendingTwoPerson.filterNot { it.id == id })
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.WINDOW_CHANGED -> {
                val p = ev.windowChanged
                val setting = if (p.hasSetting()) {
                    val s = p.setting
                    ExclusiveWindowSettingState(s.enabled, s.start, s.end, s.daysList.toList(), s.tz)
                } else null
                var status = next.status
                val existingWindow = status?.window
                if (setting != null && status != null && existingWindow != null) {
                    status = status.copy(
                        window = existingWindow.copy(
                            enabled = setting.enabled,
                            start = setting.start,
                            end = setting.end,
                            days = setting.days,
                            configVersion = p.version,
                        ),
                    )
                }
                next = next.copy(
                    status = status,
                    windowSetting = WindowChangedRecord(
                        setting = setting,
                        version = p.version,
                        by = p.by,
                        derivedTimes = p.derivedTimesMap.toMap(),
                    ),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.STORAGE_STATUS -> {
                val p = ev.storageStatus
                next = next.copy(
                    storage = StorageStatusRecord(
                        archiveStatus = p.archiveStatus.name,
                        lastPushAt = if (p.hasLastPushAt()) p.lastPushAt else null,
                        lagSeconds = if (p.hasLagSeconds()) p.lagSeconds else null,
                        targets = p.targetsList.map(ProtoMappers::backupTarget),
                    ),
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.TEST_PROGRESS -> {
                next = next.copy(tests = upsertTest(next.tests, ev.testProgress), lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.TEST_COMPLETED -> {
                next = next.copy(tests = upsertTest(next.tests, ev.testCompleted), lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CLOUDRUNNER_CHANGED -> {
                if (ev.cloudrunnerChanged.hasRunner()) {
                    val rec = ProtoMappers.cloudRunner(ev.cloudrunnerChanged.runner)
                    val idx = next.cloudRunners.indexOfFirst { it.id == rec.id }
                    val runners = if (idx >= 0) next.cloudRunners.toMutableList().apply { this[idx] = rec } else next.cloudRunners + rec
                    next = next.copy(cloudRunners = runners)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SETTING_CHANGED -> {
                val sc = ev.settingChanged
                val rec = SettingChangedRecord(sc.key, sc.scope.name, sc.oldJson, sc.newJson, sc.version, sc.by)
                val idx = next.settings.indexOfFirst { it.key == rec.key && it.scope == rec.scope }
                val list = if (idx >= 0) next.settings.toMutableList().apply { this[idx] = rec } else next.settings + rec
                next = next.copy(settings = list, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CLIENT_ERRORS_CHANGED -> {
                next = next.copy(clientErrorsCount = ev.clientErrorsChanged.count, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.PRIVACY_ACKED -> {
                val p = ev.privacyAcked
                val rec = PrivacyAckRecord(p.memberId, p.version, p.client, p.deviceId)
                val idx = next.recentPrivacyAcks.indexOfFirst { it.memberId == rec.memberId }
                val acks = if (idx >= 0) {
                    next.recentPrivacyAcks.toMutableList().apply { this[idx] = rec }
                } else {
                    next.recentPrivacyAcks + rec
                }
                next = next.copy(recentPrivacyAcks = acks, lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SIGNING_WINDOWS_PROVIDER_CHANGED -> {
                if (ev.signingWindowsProviderChanged.hasProvider()) {
                    next = next.copy(
                        windowsSigningProvider = ProtoMappers.windowsSigningProvider(ev.signingWindowsProviderChanged.provider),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SIGNING_WINDOWS_TEST -> {
                val p = ev.signingWindowsTest
                val wsp = if (next.windowsSigningProvider != null && p.hasResult()) {
                    next.windowsSigningProvider!!.copy(lastTest = ProtoMappers.testResult(p.result))
                } else next.windowsSigningProvider
                next = next.copy(
                    tests = upsertTest(next.tests, p),
                    windowsSigningProvider = wsp,
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.DEVELOPER_ACCOUNT_SAVED -> {
                if (ev.developerAccountSaved.hasAccount()) {
                    next = next.copy(
                        developerAccounts = upsertDevAccount(next.developerAccounts, ProtoMappers.developerAccount(ev.developerAccountSaved.account)),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DEVELOPER_ACCOUNT_CHECKED -> {
                if (ev.developerAccountChecked.hasAccount()) {
                    next = next.copy(
                        developerAccounts = upsertDevAccount(next.developerAccounts, ProtoMappers.developerAccount(ev.developerAccountChecked.account)),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DEVELOPER_ACCOUNT_CONFIRMED -> {
                if (ev.developerAccountConfirmed.hasAccount()) {
                    next = next.copy(
                        developerAccounts = upsertDevAccount(next.developerAccounts, ProtoMappers.developerAccount(ev.developerAccountConfirmed.account)),
                    )
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DEVINFO_REMOTE_SAVED -> {
                if (ev.devinfoRemoteSaved.hasRemote()) {
                    next = next.copy(devinfoRemote = ProtoMappers.devinfoRemote(ev.devinfoRemoteSaved.remote))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.DEVINFO_REMOTE_TESTED -> {
                val p = ev.devinfoRemoteTested
                val remote = if (next.devinfoRemote != null && p.hasResult()) {
                    next.devinfoRemote!!.copy(lastTest = ProtoMappers.testResult(p.result))
                } else next.devinfoRemote
                next = next.copy(
                    tests = upsertTest(next.tests, p),
                    devinfoRemote = remote,
                    lastOutcome = ReduceOutcome.APPLIED,
                )
            }
            Event.PayloadCase.DEVINFO_DRIFT_REPORTED -> {
                if (ev.devinfoDriftReported.hasRemote()) {
                    next = next.copy(devinfoRemote = ProtoMappers.devinfoRemote(ev.devinfoDriftReported.remote))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CHECKLIST_STARTED -> {
                if (ev.checklistStarted.hasRun()) {
                    next = next.copy(checklists = upsertChecklist(next.checklists, ProtoMappers.checklistRun(ev.checklistStarted.run)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CHECKLIST_STEP_UPDATED -> {
                if (ev.checklistStepUpdated.hasRun()) {
                    next = next.copy(checklists = upsertChecklist(next.checklists, ProtoMappers.checklistRun(ev.checklistStepUpdated.run)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CHECKLIST_COMPLETED -> {
                if (ev.checklistCompleted.hasRun()) {
                    next = next.copy(checklists = upsertChecklist(next.checklists, ProtoMappers.checklistRun(ev.checklistCompleted.run)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.CHECKLIST_CANCELLED -> {
                if (ev.checklistCancelled.hasRun()) {
                    next = next.copy(checklists = upsertChecklist(next.checklists, ProtoMappers.checklistRun(ev.checklistCancelled.run)))
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }
}

/**
 * Pure immutable reducer for `team` matching `backend/internal/stream/reducers/team.go`.
 */
object TeamReducer {
    fun initial(): TeamState = TeamState(topic = StreamTopic.TEAM)

    fun reduce(prev: TeamState, frame: ServerFrame?): TeamState {
        if (frame == null) return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        return when (frame.frameCase) {
            ServerFrame.FrameCase.SNAPSHOT -> {
                val snap = frame.snapshot
                if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.TEAM)) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
                } else if (snap.stateCase != Snapshot.StateCase.TEAM || !snap.hasTeam()) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    val data = snap.team
                    val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
                    TeamState(
                        topic = base.topic,
                        lastSeq = base.lastSeq,
                        hasSnapshot = base.hasSnapshot,
                        needsResync = base.needsResync,
                        resyncReason = base.resyncReason,
                        resyncFromSeq = base.resyncFromSeq,
                        lastOutcome = base.lastOutcome,
                        date = data.date,
                        memberIds = data.memberIdsList.toList(),
                        activeNow = data.activeNow,
                        turnsToday = data.turnsToday,
                        jobsToday = data.jobsToday,
                        needsRefresh = false,
                    )
                }
            }
            ServerFrame.FrameCase.EVENT -> reduceEvent(prev, frame.event)
            ServerFrame.FrameCase.BATCH -> {
                if (!frame.hasBatch() || frame.batch.eventsCount == 0) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    ReducerProtocol.reduceBatch(prev, frame.batch, ::reduceEvent)
                }
            }
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.TEAM),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun TeamState.withBase(b: BaseState): TeamState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceEvent(prev: TeamState, ev: Event): TeamState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.TEAM)
        if (!gate.proceed) return prev.withBase(gate.base)
        val next = prev.withBase(gate.base)
        return when (ev.payloadCase) {
            Event.PayloadCase.TEAM_CHANGED -> next.copy(
                date = ev.teamChanged.date.ifEmpty { next.date },
                needsRefresh = true,
                lastOutcome = ReduceOutcome.APPLIED,
            )
            else -> next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
    }
}

/**
 * Pure immutable reducer for `wall` matching `backend/internal/stream/reducers/wall.go` (R51).
 */
object WallReducer {
    fun initial(): WallState = WallState(topic = StreamTopic.WALL)

    fun reduce(prev: WallState, frame: ServerFrame?): WallState {
        if (frame == null) return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        return when (frame.frameCase) {
            ServerFrame.FrameCase.SNAPSHOT -> {
                val snap = frame.snapshot
                if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.WALL)) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
                } else if (snap.stateCase != Snapshot.StateCase.WALL || !snap.hasWall()) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
                    applyPayload(WallState().withBase(base), snap.wall)
                }
            }
            ServerFrame.FrameCase.EVENT -> reduceEvent(prev, frame.event)
            ServerFrame.FrameCase.BATCH -> {
                if (!frame.hasBatch() || frame.batch.eventsCount == 0) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    ReducerProtocol.reduceBatch(prev, frame.batch, ::reduceEvent)
                }
            }
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.WALL),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun WallState.withBase(b: BaseState): WallState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun applyPayload(state: WallState, data: WallSnapshot): WallState {
        val mode = if (data.mode == WallMode.WALL_MODE_UNSPECIFIED) WallMode.WALL_MODE_FULL else data.mode
        val isFull = mode == WallMode.WALL_MODE_FULL
        val isAmbient = mode == WallMode.WALL_MODE_AMBIENT

        val threads = data.threadsList.map { t ->
            WallThreadState(
                threadId = t.threadId,
                projectId = t.projectId,
                title = if (isAmbient) "" else t.title,
                status = t.status,
                activeMemberNames = t.activeMemberNamesList.toList(),
                recent = if (isFull) {
                    t.recentList.map { WallLineState(it.senderName, it.text, it.at, it.isAgent) }
                } else emptyList(),
                updatedAt = t.updatedAt,
            )
        }
        val queue = if (data.hasQueue()) {
            val q = data.queue
            WallQueueState(
                length = q.length,
                runningJobId = q.runningJobId,
                runningTitle = q.runningTitle,
                runningRouteLabel = q.runningRouteLabel,
                logTail = if (isFull) q.logTailList.toList() else emptyList(),
                heavyWindowStart = q.heavyWindowStart,
                heavyWindowEnd = q.heavyWindowEnd,
                heavyWindowActive = q.heavyWindowActive,
                runNowByName = q.runNowByName,
                runNowAt = if (q.hasRunNowAt()) q.runNowAt else null,
            )
        } else null
        val projects = data.projectsList.map { p ->
            WallProjectState(p.projectId, p.name, p.stage, p.openThreads, p.runningTurns)
        }
        return state.copy(
            mode = mode.name,
            scope = data.scope,
            threads = threads,
            queue = queue,
            projects = projects,
            generatedAt = data.generatedAt,
            language = data.language,
        )
    }

    private fun reduceEvent(prev: WallState, ev: Event): WallState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.WALL)
        if (!gate.proceed) return prev.withBase(gate.base)
        val next = prev.withBase(gate.base)
        return when (ev.payloadCase) {
            Event.PayloadCase.WALL_UPDATED -> applyPayload(next, ev.wallUpdated).copy(lastOutcome = ReduceOutcome.APPLIED)
            else -> next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
    }
}

/**
 * Pure immutable reducer for `signing` matching `backend/internal/stream/reducers/signing.go`.
 */
object SigningReducer {
    fun initial(): SigningState = SigningState(topic = StreamTopic.SIGNING)

    fun reduce(prev: SigningState, frame: ServerFrame?): SigningState {
        if (frame == null) return prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        return when (frame.frameCase) {
            ServerFrame.FrameCase.SNAPSHOT -> {
                val snap = frame.snapshot
                if (!ReducerProtocol.checkTopicMatch(prev.topic, snap.topic, TopicKind.SIGNING)) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED_TOPIC)
                } else if (snap.stateCase != Snapshot.StateCase.SIGNING || !snap.hasSigning()) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    val data = snap.signing
                    val base = ReducerProtocol.resetForSnapshot(snap.topic, snap.seq)
                    SigningState(
                        topic = base.topic,
                        lastSeq = base.lastSeq,
                        hasSnapshot = base.hasSnapshot,
                        needsResync = base.needsResync,
                        resyncReason = base.resyncReason,
                        resyncFromSeq = base.resyncFromSeq,
                        lastOutcome = base.lastOutcome,
                        pin = if (data.hasPin()) ProtoMappers.devinfoPin(data.pin) else null,
                        expiries = data.expiriesList.map(ProtoMappers::credentialExpiry),
                        recentEvents = data.recentEventsList.map(ProtoMappers::signingEvent),
                    )
                }
            }
            ServerFrame.FrameCase.EVENT -> reduceEvent(prev, frame.event)
            ServerFrame.FrameCase.BATCH -> {
                if (!frame.hasBatch() || frame.batch.eventsCount == 0) {
                    prev.copy(lastOutcome = ReduceOutcome.IGNORED)
                } else {
                    ReducerProtocol.reduceBatch(prev, frame.batch, ::reduceEvent)
                }
            }
            ServerFrame.FrameCase.RESYNC -> prev.withBase(
                ReducerProtocol.applyResyncFrame(prev.baseState(), frame.resync, TopicKind.SIGNING),
            )
            else -> prev.copy(lastOutcome = ReduceOutcome.IGNORED)
        }
    }

    private fun SigningState.withBase(b: BaseState): SigningState = copy(
        topic = b.topic,
        lastSeq = b.lastSeq,
        hasSnapshot = b.hasSnapshot,
        needsResync = b.needsResync,
        resyncReason = b.resyncReason,
        resyncFromSeq = b.resyncFromSeq,
        lastOutcome = b.lastOutcome,
    )

    private fun reduceEvent(prev: SigningState, ev: Event): SigningState {
        val gate = ReducerProtocol.eventGate(prev.baseState(), ev, TopicKind.SIGNING)
        if (!gate.proceed) return prev.withBase(gate.base)
        var next = prev.withBase(gate.base)
        when (ev.payloadCase) {
            Event.PayloadCase.SIGNING_EVENT -> {
                if (ev.signingEvent.hasEvent()) {
                    val rec = ProtoMappers.signingEvent(ev.signingEvent.event)
                    val idx = next.recentEvents.indexOfFirst { it.id == rec.id }
                    val list = if (idx >= 0) {
                        next.recentEvents.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.recentEvents + rec
                    }
                    next = next.copy(recentEvents = list)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            Event.PayloadCase.SIGNING_EXPIRY_ALERT -> {
                if (ev.signingExpiryAlert.hasCredential()) {
                    val rec = ProtoMappers.credentialExpiry(ev.signingExpiryAlert.credential)
                    val idx = next.expiries.indexOfFirst { it.id == rec.id }
                    val list = if (idx >= 0) {
                        next.expiries.toMutableList().apply { this[idx] = rec }
                    } else {
                        next.expiries + rec
                    }
                    next = next.copy(expiries = list)
                }
                next = next.copy(lastOutcome = ReduceOutcome.APPLIED)
            }
            else -> next = next.copy(lastOutcome = ReduceOutcome.UNKNOWN_EVENT)
        }
        return next
    }
}
