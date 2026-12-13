package com.guildhall.core.data.reducers

import com.guildhall.core.model.*
import com.guildhall.v1.*
import com.guildhall.v1.JobState as ProtoJobState

/**
 * Pure protobuf-javalite to canonical reducer state mappers matching `backend/internal/stream/reducers/types.go`.
 */
object ProtoMappers {

    fun memberRef(m: MemberRef?): MemberRefState? {
        if (m == null) return null
        return MemberRefState(memberId = m.memberId, name = m.name)
    }

    fun blobRef(b: BlobRef?): BlobRefState? {
        if (b == null) return null
        return BlobRefState(
            sha256 = b.sha256,
            sizeBytes = b.sizeBytes,
            contentType = b.contentType,
            name = b.name,
        )
    }

    fun attachments(list: List<Attachment>): List<AttachmentState> = list.map { a ->
        AttachmentState(
            blob = if (a.hasBlob()) blobRef(a.blob) else null,
            previewSha256 = a.previewSha256,
        )
    }

    fun reactions(list: List<Reaction>): List<ReactionState> = list.map { r ->
        ReactionState(emoji = r.emoji, memberIds = r.memberIdsList.toList())
    }

    fun message(m: Message): MessageRecord = MessageRecord(
        id = m.id,
        threadId = m.threadId,
        seq = m.seq,
        senderId = m.senderId,
        clientMsgId = m.clientMsgId,
        kind = m.kind.name,
        mode = m.mode.name,
        state = m.state.name,
        text = m.text,
        attachments = attachments(m.attachmentsList),
        turnId = m.turnId,
        createdAt = m.createdAt,
        reactions = reactions(m.reactionsList),
        replyToId = m.replyToId,
    )

    fun thread(t: Thread?): ThreadRecord? {
        if (t == null) return null
        return ThreadRecord(
            id = t.id,
            projectId = t.projectId,
            visibility = t.visibility.name,
            creatorId = t.creatorId,
            title = t.title,
            status = t.status.name,
            backendOverride = t.backendOverride,
            repositoryId = t.repositoryId,
            branch = t.branch,
            parentThreadId = t.parentThreadId,
            parentSeq = t.parentSeq,
            budgetCapMicro = if (t.hasBudgetCapMicro()) t.budgetCapMicro else null,
            lastSeq = t.lastSeq,
            createdAt = t.createdAt,
            updatedAt = t.updatedAt,
            queuedMessages = t.queuedMessages,
            waitingReason = t.waitingReason,
            unread = t.unread,
        )
    }

    fun turn(t: Turn?): TurnRecord? {
        if (t == null) return null
        return TurnRecord(
            id = t.id,
            threadId = t.threadId,
            initiatorId = t.initiatorId,
            cosenderIds = t.cosenderIdsList.toList(),
            state = t.state.name,
            backend = t.backend,
            profile = t.profile,
            model = t.model,
            effort = t.effort,
            startedAt = if (t.hasStartedAt()) t.startedAt else null,
            endedAt = if (t.hasEndedAt()) t.endedAt else null,
            tokensIn = t.tokensIn,
            tokensOut = t.tokensOut,
            costMicro = t.costMicro,
            endReason = t.endReason,
            mergedMessageSeqs = t.mergedMessageSeqsList.toList(),
        )
    }

    fun sideEffect(se: SideEffect): SideEffectRecord = SideEffectRecord(
        id = se.id,
        originKind = se.originKind,
        originId = se.originId,
        threadId = se.threadId,
        initiatorId = se.initiatorId,
        kind = se.kind,
        target = se.target,
        state = se.state.name,
        attempts = se.attempts,
        result = se.result,
        createdAt = se.createdAt,
        updatedAt = se.updatedAt,
        resolvedBy = se.resolvedBy,
        resolution = se.resolution,
    )

    fun route(r: Route?): RouteState? {
        if (r == null) return null
        return RouteState(
            kind = r.kind.name,
            nodeId = r.nodeId,
            nodeName = r.nodeName,
            cloudRunnerId = r.cloudRunnerId,
            cloudRunnerName = r.cloudRunnerName,
            label = r.label,
            reasonKey = r.reasonKey,
        )
    }

    fun signedWith(s: SignedWith?): SignedWithState? {
        if (s == null) return null
        return SignedWithState(
            appKey = s.appKey,
            method = s.method,
            devinfoCommit = s.devinfoCommit,
            label = s.label,
        )
    }

    fun manualWindow(m: ManualWindow?): ManualWindowState? {
        if (m == null) return null
        return ManualWindowState(by = m.by, byName = m.byName, at = m.at)
    }

    fun buildJob(j: BuildJob): BuildJobRecord = BuildJobRecord(
        id = j.id,
        kind = j.kind.name,
        projectId = j.projectId,
        threadId = j.threadId,
        turnId = j.turnId,
        initiatorId = j.initiatorId,
        priority = j.priority.name,
        state = j.state.name,
        enqueuedAt = j.enqueuedAt,
        startedAt = if (j.hasStartedAt()) j.startedAt else null,
        endedAt = if (j.hasEndedAt()) j.endedAt else null,
        cmd = j.cmd,
        cwdRel = j.cwdRel,
        srcCommit = j.srcCommit,
        timeoutS = j.timeoutS,
        exitCode = if (j.hasExitCode()) j.exitCode else null,
        summary = j.summary,
        artifacts = j.artifactsList.map { a ->
            ArtifactState(
                name = a.name,
                sha256 = a.sha256,
                sizeBytes = a.sizeBytes,
                retentionClass = a.retentionClass,
            )
        },
        replacedBy = j.replacedBy,
        resourceClass = j.resourceClass.name,
        route = if (j.hasRoute()) route(j.route) else null,
        nodeId = j.nodeId,
        nodeName = j.nodeName,
        ranOn = j.ranOn,
        waitingReason = j.waitingReason,
        needsSigning = j.needsSigning,
        signedWith = if (j.hasSignedWith()) signedWith(j.signedWith) else null,
        buildNumber = if (j.hasBuildNumber()) j.buildNumber else null,
        retryOf = j.retryOf,
        endReason = j.endReason,
        position = j.position,
        etaAt = if (j.hasEtaAt()) j.etaAt else null,
        nodeRequired = j.nodeRequired,
        manualWindow = if (j.hasManualWindow()) manualWindow(j.manualWindow) else null,
        heavyType = j.heavyType,
        requires = j.requiresList.toList(),
        title = j.title,
        appKey = j.appKey,
        channel = j.channel,
    )

    fun applyBuildJobPayload(
        existing: BuildJobRecord?,
        p: BuildJobPayload,
        kind: String,
    ): BuildJobRecord {
        var rec = when {
            p.hasJob() -> {
                val mapped = buildJob(p.job)
                if (existing != null) {
                    mapped.copy(
                        progressPercent = existing.progressPercent,
                        progressLabel = existing.progressLabel,
                    )
                } else {
                    mapped
                }
            }
            existing != null -> existing
            else -> BuildJobRecord()
        }
        if (p.position != 0 || kind == "build.job.position") {
            rec = rec.copy(position = p.position)
        }
        if (kind == "build.job.queued" || kind == "build.job.position") {
            rec = rec.copy(etaAt = if (p.hasEtaAt()) p.etaAt else null)
        } else if (p.hasEtaAt()) {
            rec = rec.copy(etaAt = p.etaAt)
        }
        if (p.hasRoute()) {
            rec = rec.copy(route = route(p.route))
        }
        if (kind == "build.job.started" &&
            (rec.state.isEmpty() || rec.state == ProtoJobState.JOB_STATE_UNSPECIFIED.name)
        ) {
            rec = rec.copy(state = ProtoJobState.JOB_STATE_RUNNING.name)
        }
        if (kind == "build.job.progress") {
            rec = rec.copy(
                progressPercent = if (p.hasPercent()) p.percent else null,
                progressLabel = p.label,
            )
        }
        if (kind == "build.job.ended") {
            rec = rec.copy(
                summary = if (p.summary.isNotEmpty()) p.summary else rec.summary,
                progressPercent = null,
                progressLabel = "",
            )
        }
        return rec
    }

    fun applyBuildJobRouted(j: BuildJobRecord, p: BuildJobRouted): BuildJobRecord {
        var out = j
        if (p.hasRoute()) {
            out = out.copy(
                route = route(p.route),
                nodeId = if (p.route.nodeId.isNotEmpty()) p.route.nodeId else out.nodeId,
                nodeName = if (p.route.nodeName.isNotEmpty()) p.route.nodeName else out.nodeName,
            )
        }
        if (p.node.isNotEmpty() && out.nodeName.isEmpty()) {
            out = out.copy(nodeName = p.node)
        }
        return out.copy(nodeRequired = p.nodeRequired)
    }

    fun queueStatus(s: QueueStatus?): QueueStatusState? {
        if (s == null) return null
        return QueueStatusState(
            paused = s.paused,
            pausedBy = s.pausedBy,
            pausedAt = if (s.hasPausedAt()) s.pausedAt else null,
            length = s.length,
            runningJobId = s.runningJobId,
            manualWindow = if (s.hasManualWindow()) manualWindow(s.manualWindow) else null,
        )
    }

    fun signOff(s: SignOffRequest): SignOffRequestRecord = SignOffRequestRecord(
        requestId = s.requestId,
        jobId = s.jobId,
        threadId = s.threadId,
        appKey = s.appKey,
        version = s.version,
        buildNumber = s.buildNumber,
        kind = s.kind,
        requiredSigners = s.requiredSigners,
        signers = s.signersList.map { MemberRefState(it.memberId, it.name) },
        state = s.state.name,
        expiresAt = s.expiresAt,
    )

    fun roleGrant(g: RoleGrant): RoleGrantRecord = RoleGrantRecord(
        memberId = g.memberId,
        role = g.role.name,
        scope = g.scope,
        grantedBy = g.grantedBy,
        grantedAt = g.grantedAt,
        expiresAt = if (g.hasExpiresAt()) g.expiresAt else null,
        reason = g.reason,
        grantId = g.grantId,
    )

    fun roleGrantKey(g: RoleGrantRecord): String =
        if (g.grantId.isNotEmpty()) g.grantId else "${g.memberId}|${g.role}|${g.scope}"

    fun member(m: Member?): MemberRecord? {
        if (m == null) return null
        return MemberRecord(
            id = m.id,
            name = m.name,
            status = m.status.name,
            feishuOpenId = m.feishuOpenId,
            feishuUnionId = m.feishuUnionId,
            language = m.language,
            gitName = m.gitName,
            gitEmail = m.gitEmail,
            githubLogin = m.githubLogin,
            departmentId = m.departmentId,
            departmentName = m.departmentName,
            provisionedBy = m.provisionedBy,
            provisionedAt = if (m.hasProvisionedAt()) m.provisionedAt else null,
            deactivatedAt = if (m.hasDeactivatedAt()) m.deactivatedAt else null,
            deactivatedBy = m.deactivatedBy,
            lastSignInAt = if (m.hasLastSignInAt()) m.lastSignInAt else null,
            roles = m.rolesList.map(::roleGrant),
            projectIds = m.projectIdsList.toList(),
            isOwner = m.isOwner,
            version = m.version,
            focusUntil = if (m.hasFocusUntil()) m.focusUntil else null,
        )
    }

    fun ownershipTransfer(t: OwnershipTransfer?): OwnershipTransferRecord? {
        if (t == null) return null
        return OwnershipTransferRecord(
            id = t.id,
            from = if (t.hasFrom()) memberRef(t.from) else null,
            to = if (t.hasTo()) memberRef(t.to) else null,
            startedAt = t.startedAt,
            expiresAt = t.expiresAt,
            state = t.state.name,
            resolvedAt = if (t.hasResolvedAt()) t.resolvedAt else null,
        )
    }

    fun testResult(tr: TestResult?): TestResultState? {
        if (tr == null) return null
        return TestResultState(
            testId = tr.testId,
            state = tr.state.name,
            checks = tr.checksList.map { c ->
                TestCheckState(
                    key = c.key,
                    state = c.state.name,
                    errorText = c.errorText,
                    durationMs = c.durationMs,
                    facts = c.factsMap.toMap(),
                )
            },
            startedAt = tr.startedAt,
            endedAt = if (tr.hasEndedAt()) tr.endedAt else null,
            summary = tr.summary,
        )
    }

    fun project(p: Project?): ProjectRecord? {
        if (p == null) return null
        return ProjectRecord(
            id = p.id,
            organizationId = p.organizationId,
            name = p.name,
            stage = p.stage,
            defaultBackend = p.defaultBackend,
            feishuGroupId = p.feishuGroupId,
            feishuBaseApp = p.feishuBaseApp,
            repositoryIds = p.repositoryIdsList.toList(),
            createdAt = p.createdAt,
            version = p.version,
            departmentId = p.departmentId,
        )
    }

    fun boardCard(c: BoardCard?): BoardCardState? {
        if (c == null) return null
        return BoardCardState(
            backlogItemId = c.backlogItemId,
            column = c.column,
            sortKey = c.sortKey,
            version = c.version,
        )
    }

    fun backlogItem(b: BacklogItem): BacklogItemRecord = BacklogItemRecord(
        id = b.id,
        projectId = b.projectId,
        key = b.key,
        title = b.title,
        fieldsJson = b.fieldsJson,
        version = b.version,
        feishuRecordId = b.feishuRecordId,
        syncState = b.syncState.name,
        conflicts = b.conflictsList.map { c ->
            SyncConflictState(
                field = c.field,
                localJson = c.localJson,
                remoteJson = c.remoteJson,
                baseJson = c.baseJson,
            )
        },
        updatedBy = b.updatedBy,
        updatedAt = b.updatedAt,
        card = if (b.hasCard()) boardCard(b.card) else null,
    )

    fun dailyLogEntry(e: DailyLogEntry): DailyLogEntryRecord = DailyLogEntryRecord(
        id = e.id,
        projectId = e.projectId,
        day = e.day,
        kind = e.kind,
        ref = e.ref,
        body = e.body,
        at = e.at,
    )

    fun notification(n: Notification): NotificationRecord = NotificationRecord(
        id = n.id,
        kind = n.kind,
        ref = n.ref,
        state = n.state.name,
        heldUntil = if (n.hasHeldUntil()) n.heldUntil else null,
        at = n.at,
        titleKey = n.titleKey,
        params = n.paramsMap.toMap(),
        link = n.link,
    )

    fun setting(st: Setting): SettingRecord = SettingRecord(
        key = st.key,
        scope = st.scope.name,
        valueJson = st.valueJson,
        defaultJson = st.defaultJson,
        isSet = st.isSet,
        version = st.version,
        updatedBy = st.updatedBy,
        updatedAt = if (st.hasUpdatedAt()) st.updatedAt else null,
        editRole = st.editRole,
    )

    fun privacy(p: PrivacyState?): PrivacyRecord? {
        if (p == null) return null
        return PrivacyRecord(
            currentVersion = p.currentVersion,
            ackedVersion = p.ackedVersion,
            needsAck = p.ackedVersion < p.currentVersion,
        )
    }

    fun hubProfile(p: HubProfile?): HubProfileState? {
        if (p == null) return null
        return HubProfileState(
            name = p.name.name,
            memoryBytes = p.memoryBytes,
            diskClass = p.diskClass,
            forced = p.forced,
            restartNeeded = p.restartNeeded,
            displayName = p.displayName,
            displayKey = p.displayKey,
            detected = p.detected.name,
        )
    }

    fun windowStatus(w: WindowStatus?): WindowStatusState? {
        if (w == null) return null
        return WindowStatusState(
            enabled = w.enabled,
            effective = w.effective,
            active = w.active,
            manual = w.manual,
            manualBy = w.manualBy,
            manualAt = if (w.hasManualAt()) w.manualAt else null,
            start = w.start,
            end = w.end,
            days = w.daysList.toList(),
            nextStartAt = if (w.hasNextStartAt()) w.nextStartAt else null,
            nextEndAt = if (w.hasNextEndAt()) w.nextEndAt else null,
            state = w.state.name,
            heavyJobsWaiting = w.heavyJobsWaiting,
            configVersion = w.configVersion,
        )
    }

    fun alertCounts(c: AlertCounts?): AlertCountsState? {
        if (c == null) return null
        return AlertCountsState(
            open = c.open,
            critical = c.critical,
            warning = c.warning,
            info = c.info,
            unacknowledged = c.unacknowledged,
        )
    }

    fun onDutyNow(o: OnDutyNow?): OnDutyNowState? {
        if (o == null) return null
        return OnDutyNowState(
            primary = if (o.hasPrimary()) {
                OnDutyPersonState(o.primary.memberId, o.primary.name, o.primary.until)
            } else null,
            backup = if (o.hasBackup()) {
                OnDutyPersonState(o.backup.memberId, o.backup.name, o.backup.until)
            } else null,
            rosterConfigured = o.rosterConfigured,
        )
    }

    fun hubStatus(hs: HubStatus?): HubStatusState? {
        if (hs == null) return null
        return HubStatusState(
            sentAt = hs.sentAt,
            degraded = hs.degradedList.map { d ->
                DegradedReasonState(
                    kind = d.kind.name,
                    since = d.since,
                    expectedUntil = if (d.hasExpectedUntil()) d.expectedUntil else null,
                    expectedDurationS = if (d.hasExpectedDurationS()) d.expectedDurationS else null,
                    params = d.paramsMap.toMap(),
                )
            },
            affectsMe = hs.affectsMeList.map { it.name },
            memory = if (hs.hasMemory()) {
                MemoryStatusState(
                    pressure = hs.memory.pressure.name,
                    usedBytes = hs.memory.usedBytes,
                    totalBytes = hs.memory.totalBytes,
                    swapBytes = hs.memory.swapBytes,
                    compressedBytes = hs.memory.compressedBytes,
                    swapWritesTodayBytes = hs.memory.swapWritesTodayBytes,
                )
            } else null,
            disk = if (hs.hasDisk()) {
                DiskStatusState(
                    usedPercent = hs.disk.usedPercent,
                    level = hs.disk.level,
                    freeBytes = hs.disk.freeBytes,
                )
            } else null,
            queue = if (hs.hasQueue()) {
                HubQueueStatusState(
                    paused = hs.queue.paused,
                    pausedBy = hs.queue.pausedBy,
                    pausedAt = if (hs.queue.hasPausedAt()) hs.queue.pausedAt else null,
                    length = hs.queue.length,
                    runningJobId = hs.queue.runningJobId,
                    runningRoute = hs.queue.runningRoute,
                )
            } else null,
            profile = if (hs.hasProfile()) hubProfile(hs.profile) else null,
            window = if (hs.hasWindow()) windowStatus(hs.window) else null,
            ups = if (hs.hasUps()) {
                UpsStatusState(
                    present = hs.ups.present,
                    onBattery = hs.ups.onBattery,
                    percent = hs.ups.percent,
                    minutesLeft = hs.ups.minutesLeft,
                    state = hs.ups.state.name,
                )
            } else null,
            killSwitch = if (hs.hasKillSwitch()) {
                KillSwitchStatusState(
                    on = hs.killSwitch.on,
                    scope = hs.killSwitch.scope,
                    includeBuildIntake = hs.killSwitch.includeBuildIntake,
                )
            } else null,
            recovering = hs.recovering,
            alerts = if (hs.hasAlerts()) alertCounts(hs.alerts) else null,
            onDuty = if (hs.hasOnDuty()) onDutyNow(hs.onDuty) else null,
        )
    }

    fun alert(a: Alert): AlertRecord = AlertRecord(
        id = a.id,
        kind = a.kind,
        severity = a.severity.name,
        state = a.state.name,
        source = a.source,
        subjectRef = a.subjectRef,
        titleKey = a.titleKey,
        params = a.paramsMap.toMap(),
        createdAt = a.createdAt,
        lastSeenAt = a.lastSeenAt,
        count = a.count,
        routedTo = if (a.hasRoutedTo()) memberRef(a.routedTo) else null,
        escalationLevel = a.escalationLevel,
        assignedTo = if (a.hasAssignedTo()) memberRef(a.assignedTo) else null,
        ackedBy = if (a.hasAckedBy()) memberRef(a.ackedBy) else null,
        ackedAt = if (a.hasAckedAt()) a.ackedAt else null,
        resolvedBy = if (a.hasResolvedBy()) memberRef(a.resolvedBy) else null,
        resolvedAt = if (a.hasResolvedAt()) a.resolvedAt else null,
        note = a.note,
        dedupeKey = a.dedupeKey,
    )

    fun buildNode(n: BuildNode): BuildNodeRecord = BuildNodeRecord(
        id = n.id,
        name = n.name,
        os = n.os.name,
        arch = n.arch,
        owner = if (n.hasOwner()) memberRef(n.owner) else null,
        state = n.state.name,
        capabilities = n.capabilitiesList.toList(),
        labels = n.labelsList.toList(),
        pinnedKinds = n.pinnedKindsList.map { it.name },
        trustedSigning = n.trustedSigning,
        overflow = n.overflow,
        enabled = n.enabled,
        resources = if (n.hasResources()) {
            NodeResourcesState(
                cpuCores = n.resources.cpuCores,
                memBytes = n.resources.memBytes,
                diskFreeBytes = n.resources.diskFreeBytes,
                diskTotalBytes = n.resources.diskTotalBytes,
                load1 = n.resources.load1,
                nodeTimeMs = n.resources.nodeTimeMs,
            )
        } else null,
        lastSeenAt = if (n.hasLastSeenAt()) n.lastSeenAt else null,
        version = n.version,
        certNotAfter = if (n.hasCertNotAfter()) n.certNotAfter else null,
        runningJobId = n.runningJobId,
        checks = n.checksList.map { c ->
            NodeCheckState(
                key = c.key,
                state = c.state.name,
                detailKey = c.detailKey,
                args = c.argsMap.toMap(),
                at = c.at,
            )
        },
        setupStep = if (n.hasSetupStep()) n.setupStep else null,
        clockSkewMs = if (n.hasClockSkewMs()) n.clockSkewMs else null,
        health = n.healthList.toList(),
        registeredBy = n.registeredBy,
        createdAt = n.createdAt,
        versionRow = n.versionRow,
    )

    fun twoPerson(tp: TwoPersonRequest): TwoPersonRequestRecord = TwoPersonRequestRecord(
        id = tp.id,
        action = tp.action.name,
        target = tp.target,
        summary = tp.summary,
        initiator = if (tp.hasInitiator()) memberRef(tp.initiator) else null,
        initiatedAt = tp.initiatedAt,
        expiresAt = tp.expiresAt,
        needsSuperAdmin = tp.needsSuperAdmin,
        state = tp.state.name,
        second = if (tp.hasSecond()) memberRef(tp.second) else null,
        secondAt = if (tp.hasSecondAt()) tp.secondAt else null,
        soloDueAt = if (tp.hasSoloDueAt()) tp.soloDueAt else null,
        result = tp.result,
    )

    fun handoverItem(it: HandoverItem): HandoverItemRecord = HandoverItemRecord(
        id = it.id,
        handoverId = it.handoverId,
        kind = it.kind.name,
        ref = it.ref,
        summary = it.summary,
        suggestedTo = if (it.hasSuggestedTo()) memberRef(it.suggestedTo) else null,
        state = it.state.name,
        resolvedTo = if (it.hasResolvedTo()) memberRef(it.resolvedTo) else null,
        resolvedBy = it.resolvedBy,
        resolvedAt = if (it.hasResolvedAt()) it.resolvedAt else null,
        note = it.note,
    )

    fun backupTarget(t: BackupTarget): BackupTargetRecord = BackupTargetRecord(
        id = t.id,
        name = t.name,
        kind = t.kind.name,
        secretSet = t.secretSet,
        extraRecipients = t.extraRecipientsList.toList(),
        enabled = t.enabled,
        lastTest = if (t.hasLastTest()) testResult(t.lastTest) else null,
        lastBackupAt = if (t.hasLastBackupAt()) t.lastBackupAt else null,
        lastRestoreTest = if (t.hasLastRestoreTest()) testResult(t.lastRestoreTest) else null,
        version = t.version,
    )

    fun cloudRunner(r: CloudRunner): CloudRunnerRecord = CloudRunnerRecord(
        id = r.id,
        name = r.name,
        provider = r.provider.name,
        repository = r.repository,
        labels = r.labelsList.toList(),
        secretSet = r.secretSet,
        costPerMinuteNote = r.costPerMinuteNote,
        spendCapMicro = if (r.hasSpendCapMicro()) r.spendCapMicro else null,
        spendMonthMicro = r.spendMonthMicro,
        enabled = r.enabled,
        lastTest = if (r.hasLastTest()) testResult(r.lastTest) else null,
        version = r.version,
    )

    fun windowsSigningProvider(p: WindowsSigningProvider): WindowsSigningProviderRecord =
        WindowsSigningProviderRecord(
            provider = p.provider.name,
            labelKey = p.labelKey,
            publisherSubject = p.publisherSubject,
            certExpiresAt = if (p.hasCertExpiresAt()) p.certExpiresAt else null,
            lastTest = if (p.hasLastTest()) testResult(p.lastTest) else null,
            config = if (p.hasConfig()) {
                WindowsSigningConfigState(
                    pfxDevinfoPath = p.config.pfxDevinfoPath,
                    thumbprint = p.config.thumbprint,
                    timestampUrl = p.config.timestampUrl,
                    externalEndpoint = p.config.externalEndpoint,
                    externalSecretRef = p.config.externalSecretRef,
                )
            } else null,
            version = p.version,
        )

    fun developerAccount(a: DeveloperAccount): DeveloperAccountRecord = DeveloperAccountRecord(
        id = a.id,
        platform = a.platform.name,
        accountKey = a.accountKey,
        status = a.status.name,
        lastCheck = if (a.hasLastCheck()) testResult(a.lastCheck) else null,
        confirmedBy = if (a.hasConfirmedBy()) memberRef(a.confirmedBy) else null,
        confirmedAt = if (a.hasConfirmedAt()) a.confirmedAt else null,
        version = a.version,
    )

    fun devinfoRemote(r: DevinfoRemote): DevinfoRemoteRecord = DevinfoRemoteRecord(
        url = r.url,
        authKind = r.authKind.name,
        secretSet = r.secretSet,
        sshPublicKey = r.sshPublicKey,
        hostKeyFingerprint = r.hostKeyFingerprint,
        teamMirror = if (r.hasTeamMirror()) {
            TeamMirrorState(r.teamMirror.enabled, r.teamMirror.org, r.teamMirror.team)
        } else null,
        driftLines = r.driftLinesList.toList(),
        driftReportedAt = if (r.hasDriftReportedAt()) r.driftReportedAt else null,
        lastTest = if (r.hasLastTest()) testResult(r.lastTest) else null,
        version = r.version,
    )

    fun checklistRun(r: ChecklistRun): ChecklistRunRecord = ChecklistRunRecord(
        id = r.id,
        kind = r.kind.name,
        subject = r.subject,
        startedBy = if (r.hasStartedBy()) memberRef(r.startedBy) else null,
        startedAt = r.startedAt,
        status = r.status.name,
        endedAt = if (r.hasEndedAt()) r.endedAt else null,
        steps = r.stepsList.map { st ->
            ChecklistStepRecord(
                runId = st.runId,
                index = st.index,
                key = st.key,
                status = st.status.name,
                descriptionKey = st.descriptionKey,
                links = st.linksList.map { ChecklistLinkState(it.titleKey, it.url) },
                command = st.command,
                detail = st.detail,
                autoDetected = st.autoDetected,
                required = st.required,
                updatedAt = if (st.hasUpdatedAt()) st.updatedAt else null,
            )
        },
    )

    fun devinfoPin(p: DevinfoPin?): DevinfoPinRecord? {
        if (p == null) return null
        return DevinfoPinRecord(
            commitSha = p.commitSha,
            pinnedBy = if (p.hasPinnedBy()) memberRef(p.pinnedBy) else null,
            pinnedAt = p.pinnedAt,
            verifyJobId = p.verifyJobId,
        )
    }

    fun credentialExpiry(c: CredentialExpiry): CredentialExpiryRecord = CredentialExpiryRecord(
        id = c.id,
        kind = c.kind,
        path = c.path,
        appKey = c.appKey,
        platform = c.platform.name,
        expiresAt = if (c.hasExpiresAt()) c.expiresAt else null,
        level = c.level.name,
    )

    fun signingEvent(e: SigningEvent): SigningEventRecord = SigningEventRecord(
        id = e.id,
        jobId = e.jobId,
        initiator = if (e.hasInitiator()) memberRef(e.initiator) else null,
        commitSha = e.commitSha,
        files = e.filesList.toList(),
        purpose = e.purpose,
        result = e.result,
        at = e.at,
    )
}
