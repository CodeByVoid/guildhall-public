package com.guildhall.core.model

import com.google.protobuf.ByteString
import com.guildhall.v1.*
import kotlinx.serialization.json.*
import java.util.Base64

/**
 * Proto3-JSON decoder for `guildhall.v1.ServerFrame` into generated protobuf-javalite messages
 * (Dev Plan §2.4, §2.5; ADR 0055).
 *
 * Unknown JSON fields and unknown `Event.payload` oneof cases are discarded cleanly so forward-
 * compatibility conformance fixtures (`futureExperimentFlagged`, unknown fields) decode without error.
 */
object ProtoJsonFrameDecoder {
    private val json = Json { ignoreUnknownKeys = true }

    fun decodeServerFrame(rawJson: String): ServerFrame =
        decodeServerFrame(json.parseToJsonElement(rawJson).jsonObject)

    fun decodeServerFrame(obj: JsonObject): ServerFrame {
        val b = ServerFrame.newBuilder()
        obj.obj("welcome")?.let { b.setWelcome(decodeWelcome(it)) }
        obj.obj("snapshot")?.let { b.setSnapshot(decodeSnapshot(it)) }
        obj.obj("event")?.let { b.setEvent(decodeEvent(it)) }
        obj.obj("batch")?.let { b.setBatch(decodeBatch(it)) }
        obj.obj("presenceUpdate")?.let { b.setPresenceUpdate(decodePresenceUpdate(it)) }
        obj.obj("typingUpdate")?.let { b.setTypingUpdate(decodeTypingUpdate(it)) }
        obj.obj("resync")?.let { b.setResync(decodeResync(it)) }
        obj.obj("hubStatus")?.let { b.setHubStatus(decodeHubStatus(it)) }
        obj.obj("error")?.let { b.setError(decodeStreamError(it)) }
        obj.obj("pong")?.let { b.setPong(decodePong(it)) }
        return b.build()
    }

    private fun decodeWelcome(o: JsonObject): Welcome = Welcome.newBuilder().apply {
        o.obj("member")?.let { setMember(decodeMember(it)) }
        o.long("serverTime")?.let { setServerTime(it) }
        o.obj("hubStatus")?.let { setHubStatus(decodeHubStatus(it)) }
        o.str("bootId")?.let { setBootId(it) }
        o.int("protocolVersion")?.let { setProtocolVersion(it) }
        addAllCapabilities(o.strList("capabilities"))
        o.obj("privacy")?.let { setPrivacy(decodePrivacyState(it)) }
        putAllFeatureFlags(o.boolMap("featureFlags"))
        o.obj("wall")?.let { setWall(decodeWallDevice(it)) }
    }.build()

    private fun decodeWallDevice(o: JsonObject): WallDevice = WallDevice.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("name")?.let { setName(it) }
        o.str("scope")?.let { setScope(it) }
        o.enumVal("mode", WallMode::valueOf)?.let { setMode(it) }
        o.str("ambientStart")?.let { setAmbientStart(it) }
        o.str("appVersion")?.let { setAppVersion(it) }
        o.str("pairedBy")?.let { setPairedBy(it) }
        o.long("lastSeen")?.let { setLastSeen(it) }
        o.long("revokedAt")?.let { setRevokedAt(it) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeSnapshot(o: JsonObject): Snapshot = Snapshot.newBuilder().apply {
        o.str("topic")?.let { setTopic(it) }
        o.long("seq")?.let { setSeq(it) }
        o.str("reason")?.let { setReason(it) }
        o.obj("thread")?.let { setThread(decodeThreadSnapshot(it)) }
        o.obj("project")?.let { setProject(decodeProjectSnapshot(it)) }
        o.obj("me")?.let { setMe(decodeMeSnapshot(it)) }
        o.obj("buildq")?.let { setBuildq(decodeBuildqSnapshot(it)) }
        o.obj("job")?.let { setJob(decodeJobSnapshot(it)) }
        o.obj("hub")?.let { setHub(decodeHubSnapshot(it)) }
        o.obj("team")?.let { setTeam(decodeTeamSnapshot(it)) }
        o.obj("wall")?.let { setWall(decodeWallSnapshot(it)) }
        o.obj("signing")?.let { setSigning(decodeSigningSnapshot(it)) }
    }.build()

    private fun decodeBatch(o: JsonObject): Batch = Batch.newBuilder().apply {
        addAllEvents(o.objList("events").map(::decodeEvent))
    }.build()

    private fun decodePresenceUpdate(o: JsonObject): PresenceUpdate = PresenceUpdate.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        addAllMembers(o.objList("members").map { m ->
            MemberPresence.newBuilder().apply {
                m.str("memberId")?.let { setMemberId(it) }
                m.enumVal("state", PresenceState::valueOf)?.let { setState(it) }
            }.build()
        })
    }.build()

    private fun decodeTypingUpdate(o: JsonObject): TypingUpdate = TypingUpdate.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        o.str("memberId")?.let { setMemberId(it) }
    }.build()

    private fun decodeResync(o: JsonObject): Resync = Resync.newBuilder().apply {
        o.str("topic")?.let { setTopic(it) }
        o.str("reason")?.let { setReason(it) }
    }.build()

    private fun decodeStreamError(o: JsonObject): StreamError = StreamError.newBuilder().apply {
        o.str("code")?.let { setCode(it) }
        o.str("reason")?.let { setReason(it) }
        o.str("message")?.let { setMessage(it) }
    }.build()

    private fun decodePong(o: JsonObject): Pong = Pong.newBuilder().apply {
        o.str("nonce")?.let { setNonce(it) }
    }.build()

    // ---------- Snapshots ----------

    private fun decodeThreadSnapshot(o: JsonObject): ThreadSnapshot = ThreadSnapshot.newBuilder().apply {
        o.obj("thread")?.let { setThread(decodeThread(it)) }
        addAllMessages(o.objList("messages").map(::decodeMessage))
        o.obj("runningTurn")?.let { setRunningTurn(decodeTurn(it)) }
        addAllQueued(o.objList("queued").map(::decodeMessage))
        o.obj("catchUp")?.let { setCatchUp(decodeCatchUpCard(it)) }
        addAllOpenSideEffects(o.objList("openSideEffects").map(::decodeSideEffect))
        addAllJobs(o.objList("jobs").map(::decodeBuildJob))
        addAllSignoffs(o.objList("signoffs").map(::decodeSignOffRequest))
    }.build()

    private fun decodeProjectSnapshot(o: JsonObject): ProjectSnapshot = ProjectSnapshot.newBuilder().apply {
        o.obj("project")?.let { setProject(decodeProject(it)) }
        addAllThreads(o.objList("threads").map(::decodeThread))
        addAllBacklog(o.objList("backlog").map(::decodeBacklogItem))
        addAllDailyLog(o.objList("dailyLog").map(::decodeDailyLogEntry))
        o.bool("metadataOnly")?.let { setMetadataOnly(it) }
    }.build()

    private fun decodeMeSnapshot(o: JsonObject): MeSnapshot = MeSnapshot.newBuilder().apply {
        o.obj("member")?.let { setMember(decodeMember(it)) }
        addAllNotifications(o.objList("notifications").map(::decodeNotification))
        o.int("unread")?.let { setUnread(it) }
        addAllMyJobs(o.objList("myJobs").map(::decodeBuildJob))
        addAllSettings(o.objList("settings").map(::decodeSetting))
        o.obj("privacy")?.let { setPrivacy(decodePrivacyState(it)) }
        addAllSignoffCards(o.objList("signoffCards").map(::decodeSignOffRequest))
        o.obj("pendingTransfer")?.let { setPendingTransfer(decodeOwnershipTransfer(it)) }
    }.build()

    private fun decodeBuildqSnapshot(o: JsonObject): BuildqSnapshot = BuildqSnapshot.newBuilder().apply {
        addAllJobs(o.objList("jobs").map(::decodeBuildJob))
        o.obj("status")?.let { setStatus(decodeQueueStatus(it)) }
    }.build()

    private fun decodeJobSnapshot(o: JsonObject): JobSnapshot = JobSnapshot.newBuilder().apply {
        o.obj("job")?.let { setJob(decodeBuildJob(it)) }
        o.bytes("logTail")?.let { setLogTail(it) }
        o.long("logOffset")?.let { setLogOffset(it) }
    }.build()

    private fun decodeHubSnapshot(o: JsonObject): HubSnapshot = HubSnapshot.newBuilder().apply {
        o.obj("status")?.let { setStatus(decodeHubStatus(it)) }
        addAllOpenAlerts(o.objList("openAlerts").map(::decodeAlert))
        o.obj("onDuty")?.let { setOnDuty(decodeOnDutyNow(it)) }
        addAllNodes(o.objList("nodes").map(::decodeBuildNode))
        addAllPendingTwoPerson(o.objList("pendingTwoPerson").map(::decodeTwoPersonRequest))
    }.build()

    private fun decodeTeamSnapshot(o: JsonObject): TeamSnapshot = TeamSnapshot.newBuilder().apply {
        o.str("date")?.let { setDate(it) }
        addAllMemberIds(o.strList("memberIds"))
        o.int("activeNow")?.let { setActiveNow(it) }
        o.int("turnsToday")?.let { setTurnsToday(it) }
        o.int("jobsToday")?.let { setJobsToday(it) }
    }.build()

    private fun decodeWallSnapshot(o: JsonObject): WallSnapshot = WallSnapshot.newBuilder().apply {
        o.enumVal("mode", WallMode::valueOf)?.let { setMode(it) }
        o.str("scope")?.let { setScope(it) }
        addAllThreads(o.objList("threads").map(::decodeWallThread))
        o.obj("queue")?.let { setQueue(decodeWallQueue(it)) }
        addAllProjects(o.objList("projects").map(::decodeWallProject))
        o.long("generatedAt")?.let { setGeneratedAt(it) }
        o.str("language")?.let { setLanguage(it) }
    }.build()

    private fun decodeSigningSnapshot(o: JsonObject): SigningSnapshot = SigningSnapshot.newBuilder().apply {
        o.obj("pin")?.let { setPin(decodeDevinfoPin(it)) }
        addAllExpiries(o.objList("expiries").map(::decodeCredentialExpiry))
        addAllRecentEvents(o.objList("recentEvents").map(::decodeSigningEvent))
    }.build()

    // ---------- Events ----------

    private fun decodeEvent(o: JsonObject): Event = Event.newBuilder().apply {
        o.str("topic")?.let { setTopic(it) }
        o.long("seq")?.let { setSeq(it) }
        o.long("at")?.let { setAt(it) }
        o.str("type")?.let { setType(it) }
        o.str("idempotencyKey")?.let { setIdempotencyKey(it) }

        // thread:<id>
        o.obj("messageAdded")?.let { setMessageAdded(decodeMessagePayload(it)) }
        o.obj("messageEdited")?.let { setMessageEdited(decodeMessagePayload(it)) }
        o.obj("messageWithdrawn")?.let { setMessageWithdrawn(decodeMessagePayload(it)) }
        o.obj("queueChanged")?.let { setQueueChanged(decodeQueueChanged(it)) }
        o.obj("turnStarted")?.let { setTurnStarted(decodeTurnPayload(it)) }
        o.obj("turnWaiting")?.let { setTurnWaiting(decodeTurnWaiting(it)) }
        o.obj("turnEnded")?.let { setTurnEnded(decodeTurnPayload(it)) }
        o.obj("agentTextDelta")?.let { setAgentTextDelta(decodeAgentText(it)) }
        o.obj("agentTextFinal")?.let { setAgentTextFinal(decodeAgentText(it)) }
        o.obj("agentReasoningSummary")?.let { setAgentReasoningSummary(decodeAgentText(it)) }
        o.obj("agentPlan")?.let { setAgentPlan(decodeAgentPlan(it)) }
        o.obj("agentToolStarted")?.let { setAgentToolStarted(decodeAgentTool(it)) }
        o.obj("agentToolUpdated")?.let { setAgentToolUpdated(decodeAgentTool(it)) }
        o.obj("agentToolEnded")?.let { setAgentToolEnded(decodeAgentTool(it)) }
        o.obj("agentTerminalOutput")?.let { setAgentTerminalOutput(decodeAgentTerminalOutput(it)) }
        o.obj("agentFileChanged")?.let { setAgentFileChanged(decodeAgentFileChanged(it)) }
        o.obj("agentUsage")?.let { setAgentUsage(decodeAgentUsage(it)) }
        o.obj("agentQuestion")?.let { setAgentQuestion(decodeAgentQuestion(it)) }
        o.obj("approvalRequested")?.let { setApprovalRequested(decodeApprovalPayload(it)) }
        o.obj("approvalUpdated")?.let { setApprovalUpdated(decodeApprovalPayload(it)) }
        o.obj("buildJobQueued")?.let { setBuildJobQueued(decodeBuildJobPayload(it)) }
        o.obj("buildJobPosition")?.let { setBuildJobPosition(decodeBuildJobPayload(it)) }
        o.obj("buildJobStarted")?.let { setBuildJobStarted(decodeBuildJobPayload(it)) }
        o.obj("buildJobProgress")?.let { setBuildJobProgress(decodeBuildJobPayload(it)) }
        o.obj("buildJobEnded")?.let { setBuildJobEnded(decodeBuildJobPayload(it)) }
        o.obj("lockWaiting")?.let { setLockWaiting(decodeLockPayload(it)) }
        o.obj("lockAcquired")?.let { setLockAcquired(decodeLockPayload(it)) }
        o.obj("lockReleased")?.let { setLockReleased(decodeLockPayload(it)) }
        o.obj("sideEffectPlanned")?.let { setSideEffectPlanned(decodeSideEffectPayload(it)) }
        o.obj("sideEffectConfirmed")?.let { setSideEffectConfirmed(decodeSideEffectPayload(it)) }
        o.obj("sideEffectFailed")?.let { setSideEffectFailed(decodeSideEffectPayload(it)) }
        o.obj("sideEffectUncertain")?.let { setSideEffectUncertain(decodeSideEffectPayload(it)) }
        o.obj("catchupUpdated")?.let { setCatchupUpdated(decodeCatchUpPayload(it)) }
        o.obj("commentAdded")?.let { setCommentAdded(decodeMessagePayload(it)) }
        o.obj("reactionChanged")?.let { setReactionChanged(decodeReactionChanged(it)) }
        o.obj("decisionPinned")?.let { setDecisionPinned(decodeDecisionPayload(it)) }
        o.obj("threadRenamed")?.let { setThreadRenamed(decodeThreadPayload(it)) }
        o.obj("threadStatus")?.let { setThreadStatus(decodeThreadPayload(it)) }
        o.obj("threadInterrupted")?.let { setThreadInterrupted(decodeThreadInterrupted(it)) }
        o.obj("threadMovedToProject")?.let { setThreadMovedToProject(decodeThreadPayload(it)) }
        o.obj("releaseSignoffRequested")?.let { setReleaseSignoffRequested(decodeSignOffPayload(it)) }
        o.obj("releaseSignoffUpdated")?.let { setReleaseSignoffUpdated(decodeSignOffPayload(it)) }

        // project:<id>
        o.obj("threadUpdated")?.let { setThreadUpdated(decodeThreadPayload(it)) }
        o.obj("backlogUpdated")?.let { setBacklogUpdated(decodeBacklogPayload(it)) }
        o.obj("boardCardMoved")?.let { setBoardCardMoved(decodeBoardCardPayload(it)) }
        o.obj("dailylogAdded")?.let { setDailylogAdded(decodeDailyLogPayload(it)) }

        // buildq
        o.obj("buildqChanged")?.let { setBuildqChanged(decodeBuildqChanged(it)) }
        o.obj("buildJobRouted")?.let { setBuildJobRouted(decodeBuildJobRouted(it)) }
        o.obj("buildJobManualWindow")?.let { setBuildJobManualWindow(decodeManualWindowPayload(it)) }

        // job:<id>
        o.obj("jobLog")?.let { setJobLog(decodeJobLogPayload(it)) }

        // me
        o.obj("privacyNoticePublished")?.let { setPrivacyNoticePublished(decodePrivacyNoticePublished(it)) }
        o.obj("alertRouted")?.let { setAlertRouted(decodeAlertRouted(it)) }
        o.obj("diagnosticsChanged")?.let { setDiagnosticsChanged(decodeListChanged(it)) }
        o.obj("signingCard")?.let { setSigningCard(decodeSignOffPayload(it)) }
        o.obj("notificationAdded")?.let { setNotificationAdded(decodeNotificationPayload(it)) }
        o.obj("notificationUpdated")?.let { setNotificationUpdated(decodeNotificationPayload(it)) }
        o.obj("flagsChanged")?.let { setFlagsChanged(decodeFlagsChanged(it)) }

        // hub
        o.obj("hubProfile")?.let { setHubProfile(decodeHubProfilePayload(it)) }
        o.obj("hubGuard")?.let { setHubGuard(decodeHubGuard(it)) }
        o.obj("hubWindow")?.let { setHubWindow(decodeHubWindowPayload(it)) }
        o.obj("nodeState")?.let { setNodeState(decodeNodeStatePayload(it)) }
        o.obj("nodesChanged")?.let { setNodesChanged(decodeListChanged(it)) }
        o.obj("scheduleMissed")?.let { setScheduleMissed(decodeScheduleMissed(it)) }
        o.obj("alertRaised")?.let { setAlertRaised(decodeAlertPayload(it)) }
        o.obj("alertAcked")?.let { setAlertAcked(decodeAlertPayload(it)) }
        o.obj("alertAssigned")?.let { setAlertAssigned(decodeAlertPayload(it)) }
        o.obj("alertResolved")?.let { setAlertResolved(decodeAlertPayload(it)) }
        o.obj("alertCleared")?.let { setAlertCleared(decodeAlertPayload(it)) }
        o.obj("ondutyChanged")?.let { setOndutyChanged(decodeOnDutyChanged(it)) }
        o.obj("memberProvisioned")?.let { setMemberProvisioned(decodeMemberPayload(it)) }
        o.obj("memberActivated")?.let { setMemberActivated(decodeMemberPayload(it)) }
        o.obj("memberDeactivated")?.let { setMemberDeactivated(decodeMemberPayload(it)) }
        o.obj("memberReactivated")?.let { setMemberReactivated(decodeMemberPayload(it)) }
        o.obj("memberUpdated")?.let { setMemberUpdated(decodeMemberPayload(it)) }
        o.obj("roleGranted")?.let { setRoleGranted(decodeRolePayload(it)) }
        o.obj("roleRevoked")?.let { setRoleRevoked(decodeRolePayload(it)) }
        o.obj("ownershipTransferStarted")?.let { setOwnershipTransferStarted(decodeOwnershipPayload(it)) }
        o.obj("ownershipTransferred")?.let { setOwnershipTransferred(decodeOwnershipPayload(it)) }
        o.obj("handoverStarted")?.let { setHandoverStarted(decodeHandoverPayload(it)) }
        o.obj("handoverItemResolved")?.let { setHandoverItemResolved(decodeHandoverPayload(it)) }
        o.obj("handoverCompleted")?.let { setHandoverCompleted(decodeHandoverPayload(it)) }
        o.obj("twopersonRequested")?.let { setTwopersonRequested(decodeTwoPersonPayload(it)) }
        o.obj("twopersonConfirmed")?.let { setTwopersonConfirmed(decodeTwoPersonPayload(it)) }
        o.obj("twopersonCancelled")?.let { setTwopersonCancelled(decodeTwoPersonPayload(it)) }
        o.obj("twopersonExpired")?.let { setTwopersonExpired(decodeTwoPersonPayload(it)) }
        o.obj("windowChanged")?.let { setWindowChanged(decodeWindowChanged(it)) }
        o.obj("storageStatus")?.let { setStorageStatus(decodeStorageStatus(it)) }
        o.obj("testProgress")?.let { setTestProgress(decodeTestPayload(it)) }
        o.obj("testCompleted")?.let { setTestCompleted(decodeTestPayload(it)) }
        o.obj("cloudrunnerChanged")?.let { setCloudrunnerChanged(decodeCloudRunnerPayload(it)) }
        o.obj("settingChanged")?.let { setSettingChanged(decodeSettingChanged(it)) }
        o.obj("clientErrorsChanged")?.let { setClientErrorsChanged(decodeListChanged(it)) }
        o.obj("privacyAcked")?.let { setPrivacyAcked(decodePrivacyAcked(it)) }
        o.obj("signingWindowsProviderChanged")?.let {
            setSigningWindowsProviderChanged(decodeWindowsProviderPayload(it))
        }
        o.obj("signingWindowsTest")?.let { setSigningWindowsTest(decodeTestPayload(it)) }
        o.obj("developerAccountSaved")?.let { setDeveloperAccountSaved(decodeDeveloperAccountPayload(it)) }
        o.obj("developerAccountChecked")?.let { setDeveloperAccountChecked(decodeDeveloperAccountPayload(it)) }
        o.obj("developerAccountConfirmed")?.let { setDeveloperAccountConfirmed(decodeDeveloperAccountPayload(it)) }
        o.obj("devinfoRemoteSaved")?.let { setDevinfoRemoteSaved(decodeDevinfoRemotePayload(it)) }
        o.obj("devinfoRemoteTested")?.let { setDevinfoRemoteTested(decodeTestPayload(it)) }
        o.obj("devinfoDriftReported")?.let { setDevinfoDriftReported(decodeDevinfoRemotePayload(it)) }
        o.obj("checklistStarted")?.let { setChecklistStarted(decodeChecklistPayload(it)) }
        o.obj("checklistStepUpdated")?.let { setChecklistStepUpdated(decodeChecklistPayload(it)) }
        o.obj("checklistCompleted")?.let { setChecklistCompleted(decodeChecklistPayload(it)) }
        o.obj("checklistCancelled")?.let { setChecklistCancelled(decodeChecklistPayload(it)) }

        // signing / team / wall
        o.obj("signingEvent")?.let { setSigningEvent(decodeSigningEventPayload(it)) }
        o.obj("signingExpiryAlert")?.let { setSigningExpiryAlert(decodeSigningExpiryAlert(it)) }
        o.obj("teamChanged")?.let { setTeamChanged(decodeTeamChanged(it)) }
        o.obj("wallUpdated")?.let { setWallUpdated(decodeWallSnapshot(it)) }
    }.build()

    // ---------- Domain message decoders ----------

    private fun decodeMemberRef(o: JsonObject): MemberRef = MemberRef.newBuilder().apply {
        o.str("memberId")?.let { setMemberId(it) }
        o.str("name")?.let { setName(it) }
    }.build()

    private fun decodeBlobRef(o: JsonObject): BlobRef = BlobRef.newBuilder().apply {
        o.str("sha256")?.let { setSha256(it) }
        o.long("sizeBytes")?.let { setSizeBytes(it) }
        o.str("contentType")?.let { setContentType(it) }
        o.str("name")?.let { setName(it) }
    }.build()

    private fun decodeAttachment(o: JsonObject): Attachment = Attachment.newBuilder().apply {
        o.obj("blob")?.let { setBlob(decodeBlobRef(it)) }
        o.str("previewSha256")?.let { setPreviewSha256(it) }
    }.build()

    private fun decodeReaction(o: JsonObject): Reaction = Reaction.newBuilder().apply {
        o.str("emoji")?.let { setEmoji(it) }
        addAllMemberIds(o.strList("memberIds"))
    }.build()

    private fun decodeMessage(o: JsonObject): Message = Message.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("threadId")?.let { setThreadId(it) }
        o.long("seq")?.let { setSeq(it) }
        o.str("senderId")?.let { setSenderId(it) }
        o.str("clientMsgId")?.let { setClientMsgId(it) }
        o.enumVal("kind", MessageKind::valueOf)?.let { setKind(it) }
        o.enumVal("mode", MessageMode::valueOf)?.let { setMode(it) }
        o.enumVal("state", MessageState::valueOf)?.let { setState(it) }
        o.str("text")?.let { setText(it) }
        addAllAttachments(o.objList("attachments").map(::decodeAttachment))
        o.str("turnId")?.let { setTurnId(it) }
        o.long("createdAt")?.let { setCreatedAt(it) }
        addAllReactions(o.objList("reactions").map(::decodeReaction))
        o.str("replyToId")?.let { setReplyToId(it) }
    }.build()

    private fun decodeThread(o: JsonObject): Thread = Thread.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("projectId")?.let { setProjectId(it) }
        o.enumVal("visibility", ThreadVisibility::valueOf)?.let { setVisibility(it) }
        o.str("creatorId")?.let { setCreatorId(it) }
        o.str("title")?.let { setTitle(it) }
        o.enumVal("status", ThreadStatus::valueOf)?.let { setStatus(it) }
        o.str("backendOverride")?.let { setBackendOverride(it) }
        o.str("repositoryId")?.let { setRepositoryId(it) }
        o.str("branch")?.let { setBranch(it) }
        o.str("parentThreadId")?.let { setParentThreadId(it) }
        o.long("parentSeq")?.let { setParentSeq(it) }
        o.long("budgetCapMicro")?.let { setBudgetCapMicro(it) }
        o.long("lastSeq")?.let { setLastSeq(it) }
        o.long("createdAt")?.let { setCreatedAt(it) }
        o.long("updatedAt")?.let { setUpdatedAt(it) }
        o.int("queuedMessages")?.let { setQueuedMessages(it) }
        o.str("waitingReason")?.let { setWaitingReason(it) }
        o.long("unread")?.let { setUnread(it) }
    }.build()

    private fun decodeTurn(o: JsonObject): Turn = Turn.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("threadId")?.let { setThreadId(it) }
        o.str("initiatorId")?.let { setInitiatorId(it) }
        addAllCosenderIds(o.strList("cosenderIds"))
        o.enumVal("state", TurnState::valueOf)?.let { setState(it) }
        o.str("backend")?.let { setBackend(it) }
        o.str("profile")?.let { setProfile(it) }
        o.str("model")?.let { setModel(it) }
        o.str("effort")?.let { setEffort(it) }
        o.long("startedAt")?.let { setStartedAt(it) }
        o.long("endedAt")?.let { setEndedAt(it) }
        o.long("tokensIn")?.let { setTokensIn(it) }
        o.long("tokensOut")?.let { setTokensOut(it) }
        o.long("costMicro")?.let { setCostMicro(it) }
        o.str("endReason")?.let { setEndReason(it) }
        addAllMergedMessageSeqs(o.longList("mergedMessageSeqs"))
    }.build()

    private fun decodeCatchUpCard(o: JsonObject): CatchUpCard = CatchUpCard.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        o.str("text")?.let { setText(it) }
        o.long("updatedAt")?.let { setUpdatedAt(it) }
        o.str("updatedBy")?.let { setUpdatedBy(it) }
        o.long("version")?.let { setVersion(it) }
        o.long("coversUpToSeq")?.let { setCoversUpToSeq(it) }
    }.build()

    private fun decodeSideEffect(o: JsonObject): SideEffect = SideEffect.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("originKind")?.let { setOriginKind(it) }
        o.str("originId")?.let { setOriginId(it) }
        o.str("threadId")?.let { setThreadId(it) }
        o.str("initiatorId")?.let { setInitiatorId(it) }
        o.str("kind")?.let { setKind(it) }
        o.str("target")?.let { setTarget(it) }
        o.enumVal("state", SideEffectState::valueOf)?.let { setState(it) }
        o.int("attempts")?.let { setAttempts(it) }
        o.str("result")?.let { setResult(it) }
        o.long("createdAt")?.let { setCreatedAt(it) }
        o.long("updatedAt")?.let { setUpdatedAt(it) }
        o.str("resolvedBy")?.let { setResolvedBy(it) }
        o.str("resolution")?.let { setResolution(it) }
    }.build()

    private fun decodeRoute(o: JsonObject): Route = Route.newBuilder().apply {
        o.enumVal("kind", RouteKind::valueOf)?.let { setKind(it) }
        o.str("nodeId")?.let { setNodeId(it) }
        o.str("nodeName")?.let { setNodeName(it) }
        o.str("cloudRunnerId")?.let { setCloudRunnerId(it) }
        o.str("cloudRunnerName")?.let { setCloudRunnerName(it) }
        o.str("label")?.let { setLabel(it) }
        o.str("reasonKey")?.let { setReasonKey(it) }
    }.build()

    private fun decodeSignedWith(o: JsonObject): SignedWith = SignedWith.newBuilder().apply {
        o.str("appKey")?.let { setAppKey(it) }
        o.str("method")?.let { setMethod(it) }
        o.str("devinfoCommit")?.let { setDevinfoCommit(it) }
        o.str("label")?.let { setLabel(it) }
    }.build()

    private fun decodeManualWindow(o: JsonObject): ManualWindow = ManualWindow.newBuilder().apply {
        o.str("by")?.let { setBy(it) }
        o.str("byName")?.let { setByName(it) }
        o.long("at")?.let { setAt(it) }
    }.build()

    private fun decodeArtifact(o: JsonObject): Artifact = Artifact.newBuilder().apply {
        o.str("name")?.let { setName(it) }
        o.str("sha256")?.let { setSha256(it) }
        o.long("sizeBytes")?.let { setSizeBytes(it) }
        o.str("retentionClass")?.let { setRetentionClass(it) }
    }.build()

    private fun decodeBuildJob(o: JsonObject): BuildJob = BuildJob.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.enumVal("kind", JobKind::valueOf)?.let { setKind(it) }
        o.str("projectId")?.let { setProjectId(it) }
        o.str("threadId")?.let { setThreadId(it) }
        o.str("turnId")?.let { setTurnId(it) }
        o.str("initiatorId")?.let { setInitiatorId(it) }
        o.enumVal("priority", JobPriority::valueOf)?.let { setPriority(it) }
        o.enumVal("state", com.guildhall.v1.JobState::valueOf)?.let { setState(it) }
        o.long("enqueuedAt")?.let { setEnqueuedAt(it) }
        o.long("startedAt")?.let { setStartedAt(it) }
        o.long("endedAt")?.let { setEndedAt(it) }
        o.str("cmd")?.let { setCmd(it) }
        o.str("cwdRel")?.let { setCwdRel(it) }
        o.str("srcCommit")?.let { setSrcCommit(it) }
        o.int("timeoutS")?.let { setTimeoutS(it) }
        o.int("exitCode")?.let { setExitCode(it) }
        o.str("summary")?.let { setSummary(it) }
        addAllArtifacts(o.objList("artifacts").map(::decodeArtifact))
        o.str("replacedBy")?.let { setReplacedBy(it) }
        o.enumVal("resourceClass", ResourceClass::valueOf)?.let { setResourceClass(it) }
        o.obj("route")?.let { setRoute(decodeRoute(it)) }
        o.str("nodeId")?.let { setNodeId(it) }
        o.str("nodeName")?.let { setNodeName(it) }
        o.str("ranOn")?.let { setRanOn(it) }
        o.str("waitingReason")?.let { setWaitingReason(it) }
        o.bool("needsSigning")?.let { setNeedsSigning(it) }
        o.obj("signedWith")?.let { setSignedWith(decodeSignedWith(it)) }
        o.long("buildNumber")?.let { setBuildNumber(it) }
        o.str("retryOf")?.let { setRetryOf(it) }
        o.str("endReason")?.let { setEndReason(it) }
        o.int("position")?.let { setPosition(it) }
        o.long("etaAt")?.let { setEtaAt(it) }
        o.bool("nodeRequired")?.let { setNodeRequired(it) }
        o.obj("manualWindow")?.let { setManualWindow(decodeManualWindow(it)) }
        o.str("heavyType")?.let { setHeavyType(it) }
        addAllRequires(o.strList("requires"))
        o.str("title")?.let { setTitle(it) }
        o.str("appKey")?.let { setAppKey(it) }
        o.str("channel")?.let { setChannel(it) }
    }.build()

    private fun decodeQueueStatus(o: JsonObject): QueueStatus = QueueStatus.newBuilder().apply {
        o.bool("paused")?.let { setPaused(it) }
        o.str("pausedBy")?.let { setPausedBy(it) }
        o.long("pausedAt")?.let { setPausedAt(it) }
        o.int("length")?.let { setLength(it) }
        o.str("runningJobId")?.let { setRunningJobId(it) }
        o.obj("manualWindow")?.let { setManualWindow(decodeManualWindow(it)) }
    }.build()

    private fun decodeSignOffRequest(o: JsonObject): SignOffRequest = SignOffRequest.newBuilder().apply {
        o.str("requestId")?.let { setRequestId(it) }
        o.str("jobId")?.let { setJobId(it) }
        o.str("threadId")?.let { setThreadId(it) }
        o.str("appKey")?.let { setAppKey(it) }
        o.str("version")?.let { setVersion(it) }
        o.long("buildNumber")?.let { setBuildNumber(it) }
        o.str("kind")?.let { setKind(it) }
        o.int("requiredSigners")?.let { setRequiredSigners(it) }
        addAllSigners(o.objList("signers").map(::decodeMemberRef))
        o.enumVal("state", SignOffState::valueOf)?.let { setState(it) }
        o.long("expiresAt")?.let { setExpiresAt(it) }
    }.build()

    private fun decodeProject(o: JsonObject): Project = Project.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("organizationId")?.let { setOrganizationId(it) }
        o.str("name")?.let { setName(it) }
        o.str("stage")?.let { setStage(it) }
        o.str("defaultBackend")?.let { setDefaultBackend(it) }
        o.str("feishuGroupId")?.let { setFeishuGroupId(it) }
        o.str("feishuBaseApp")?.let { setFeishuBaseApp(it) }
        addAllRepositoryIds(o.strList("repositoryIds"))
        o.long("createdAt")?.let { setCreatedAt(it) }
        o.long("version")?.let { setVersion(it) }
        o.str("departmentId")?.let { setDepartmentId(it) }
    }.build()

    private fun decodeBoardCard(o: JsonObject): BoardCard = BoardCard.newBuilder().apply {
        o.str("backlogItemId")?.let { setBacklogItemId(it) }
        o.str("column")?.let { setColumn(it) }
        o.str("sortKey")?.let { setSortKey(it) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeSyncConflict(o: JsonObject): SyncConflict = SyncConflict.newBuilder().apply {
        o.str("field")?.let { setField(it) }
        o.str("localJson")?.let { setLocalJson(it) }
        o.str("remoteJson")?.let { setRemoteJson(it) }
        o.str("baseJson")?.let { setBaseJson(it) }
    }.build()

    private fun decodeBacklogItem(o: JsonObject): BacklogItem = BacklogItem.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("projectId")?.let { setProjectId(it) }
        o.str("key")?.let { setKey(it) }
        o.str("title")?.let { setTitle(it) }
        o.str("fieldsJson")?.let { setFieldsJson(it) }
        o.long("version")?.let { setVersion(it) }
        o.str("feishuRecordId")?.let { setFeishuRecordId(it) }
        o.enumVal("syncState", SyncState::valueOf)?.let { setSyncState(it) }
        addAllConflicts(o.objList("conflicts").map(::decodeSyncConflict))
        o.str("updatedBy")?.let { setUpdatedBy(it) }
        o.long("updatedAt")?.let { setUpdatedAt(it) }
        o.obj("card")?.let { setCard(decodeBoardCard(it)) }
    }.build()

    private fun decodeDailyLogEntry(o: JsonObject): DailyLogEntry = DailyLogEntry.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("projectId")?.let { setProjectId(it) }
        o.str("day")?.let { setDay(it) }
        o.str("kind")?.let { setKind(it) }
        o.str("ref")?.let { setRef(it) }
        o.str("body")?.let { setBody(it) }
        o.long("at")?.let { setAt(it) }
    }.build()

    private fun decodeRoleGrant(o: JsonObject): RoleGrant = RoleGrant.newBuilder().apply {
        o.str("memberId")?.let { setMemberId(it) }
        o.enumVal("role", Role::valueOf)?.let { setRole(it) }
        o.str("scope")?.let { setScope(it) }
        o.str("grantedBy")?.let { setGrantedBy(it) }
        o.long("grantedAt")?.let { setGrantedAt(it) }
        o.long("expiresAt")?.let { setExpiresAt(it) }
        o.str("reason")?.let { setReason(it) }
        o.str("grantId")?.let { setGrantId(it) }
    }.build()

    private fun decodeMember(o: JsonObject): Member = Member.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("name")?.let { setName(it) }
        o.enumVal("status", MemberStatus::valueOf)?.let { setStatus(it) }
        o.str("feishuOpenId")?.let { setFeishuOpenId(it) }
        o.str("feishuUnionId")?.let { setFeishuUnionId(it) }
        o.str("language")?.let { setLanguage(it) }
        o.str("gitName")?.let { setGitName(it) }
        o.str("gitEmail")?.let { setGitEmail(it) }
        o.str("githubLogin")?.let { setGithubLogin(it) }
        o.str("departmentId")?.let { setDepartmentId(it) }
        o.str("departmentName")?.let { setDepartmentName(it) }
        o.str("provisionedBy")?.let { setProvisionedBy(it) }
        o.long("provisionedAt")?.let { setProvisionedAt(it) }
        o.long("deactivatedAt")?.let { setDeactivatedAt(it) }
        o.str("deactivatedBy")?.let { setDeactivatedBy(it) }
        o.long("lastSignInAt")?.let { setLastSignInAt(it) }
        addAllRoles(o.objList("roles").map(::decodeRoleGrant))
        addAllProjectIds(o.strList("projectIds"))
        o.bool("isOwner")?.let { setIsOwner(it) }
        o.long("version")?.let { setVersion(it) }
        o.long("focusUntil")?.let { setFocusUntil(it) }
    }.build()

    private fun decodeNotification(o: JsonObject): Notification = Notification.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("kind")?.let { setKind(it) }
        o.str("ref")?.let { setRef(it) }
        o.enumVal("state", NotificationState::valueOf)?.let { setState(it) }
        o.long("heldUntil")?.let { setHeldUntil(it) }
        o.long("at")?.let { setAt(it) }
        o.str("titleKey")?.let { setTitleKey(it) }
        putAllParams(o.strMap("params"))
        o.str("link")?.let { setLink(it) }
    }.build()

    private fun decodeSetting(o: JsonObject): Setting = Setting.newBuilder().apply {
        o.str("key")?.let { setKey(it) }
        o.enumVal("scope", SettingScope::valueOf)?.let { setScope(it) }
        o.str("valueJson")?.let { setValueJson(it) }
        o.str("defaultJson")?.let { setDefaultJson(it) }
        o.bool("isSet")?.let { setIsSet(it) }
        o.long("version")?.let { setVersion(it) }
        o.str("updatedBy")?.let { setUpdatedBy(it) }
        o.long("updatedAt")?.let { setUpdatedAt(it) }
        o.str("editRole")?.let { setEditRole(it) }
    }.build()

    private fun decodePrivacyState(o: JsonObject): PrivacyState = PrivacyState.newBuilder().apply {
        o.int("currentVersion")?.let { setCurrentVersion(it) }
        o.int("ackedVersion")?.let { setAckedVersion(it) }
    }.build()

    private fun decodeOwnershipTransfer(o: JsonObject): OwnershipTransfer = OwnershipTransfer.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.obj("from")?.let { setFrom(decodeMemberRef(it)) }
        o.obj("to")?.let { setTo(decodeMemberRef(it)) }
        o.long("startedAt")?.let { setStartedAt(it) }
        o.long("expiresAt")?.let { setExpiresAt(it) }
        o.enumVal("state", OwnershipTransferState::valueOf)?.let { setState(it) }
        o.long("resolvedAt")?.let { setResolvedAt(it) }
    }.build()

    private fun decodeHubProfile(o: JsonObject): HubProfile = HubProfile.newBuilder().apply {
        o.enumVal("name", ProfileName::valueOf)?.let { setName(it) }
        o.long("memoryBytes")?.let { setMemoryBytes(it) }
        o.str("diskClass")?.let { setDiskClass(it) }
        o.bool("forced")?.let { setForced(it) }
        o.bool("restartNeeded")?.let { setRestartNeeded(it) }
        o.str("displayName")?.let { setDisplayName(it) }
        o.str("displayKey")?.let { setDisplayKey(it) }
        o.enumVal("detected", ProfileName::valueOf)?.let { setDetected(it) }
    }.build()

    private fun decodeWindowStatus(o: JsonObject): WindowStatus = WindowStatus.newBuilder().apply {
        o.bool("enabled")?.let { setEnabled(it) }
        o.bool("effective")?.let { setEffective(it) }
        o.bool("active")?.let { setActive(it) }
        o.bool("manual")?.let { setManual(it) }
        o.str("manualBy")?.let { setManualBy(it) }
        o.long("manualAt")?.let { setManualAt(it) }
        o.str("start")?.let { setStart(it) }
        o.str("end")?.let { setEnd(it) }
        addAllDays(o.strList("days"))
        o.long("nextStartAt")?.let { setNextStartAt(it) }
        o.long("nextEndAt")?.let { setNextEndAt(it) }
        o.enumVal("state", WindowState::valueOf)?.let { setState(it) }
        o.int("heavyJobsWaiting")?.let { setHeavyJobsWaiting(it) }
        o.long("configVersion")?.let { setConfigVersion(it) }
    }.build()

    private fun decodeAlertCounts(o: JsonObject): AlertCounts = AlertCounts.newBuilder().apply {
        o.int("open")?.let { setOpen(it) }
        o.int("critical")?.let { setCritical(it) }
        o.int("warning")?.let { setWarning(it) }
        o.int("info")?.let { setInfo(it) }
        o.int("unacknowledged")?.let { setUnacknowledged(it) }
    }.build()

    private fun decodeOnDutyPerson(o: JsonObject): OnDutyPerson = OnDutyPerson.newBuilder().apply {
        o.str("memberId")?.let { setMemberId(it) }
        o.str("name")?.let { setName(it) }
        o.long("until")?.let { setUntil(it) }
    }.build()

    private fun decodeOnDutyNow(o: JsonObject): OnDutyNow = OnDutyNow.newBuilder().apply {
        o.obj("primary")?.let { setPrimary(decodeOnDutyPerson(it)) }
        o.obj("backup")?.let { setBackup(decodeOnDutyPerson(it)) }
        o.bool("rosterConfigured")?.let { setRosterConfigured(it) }
    }.build()

    private fun decodeHubStatus(o: JsonObject): HubStatus = HubStatus.newBuilder().apply {
        o.long("sentAt")?.let { setSentAt(it) }
        addAllDegraded(o.objList("degraded").map { d ->
            DegradedReason.newBuilder().apply {
                d.enumVal("kind", DegradedKind::valueOf)?.let { setKind(it) }
                d.long("since")?.let { setSince(it) }
                d.long("expectedUntil")?.let { setExpectedUntil(it) }
                d.long("expectedDurationS")?.let { setExpectedDurationS(it) }
                putAllParams(d.strMap("params"))
            }.build()
        })
        addAllAffectsMe(o.enumList("affectsMe", DegradedKind::valueOf))
        o.obj("memory")?.let { m ->
            setMemory(MemoryStatus.newBuilder().apply {
                m.enumVal("pressure", MemoryPressure::valueOf)?.let { setPressure(it) }
                m.long("usedBytes")?.let { setUsedBytes(it) }
                m.long("totalBytes")?.let { setTotalBytes(it) }
                m.long("swapBytes")?.let { setSwapBytes(it) }
                m.long("compressedBytes")?.let { setCompressedBytes(it) }
                m.long("swapWritesTodayBytes")?.let { setSwapWritesTodayBytes(it) }
            }.build())
        }
        o.obj("disk")?.let { d ->
            setDisk(DiskStatus.newBuilder().apply {
                d.int("usedPercent")?.let { setUsedPercent(it) }
                d.int("level")?.let { setLevel(it) }
                d.long("freeBytes")?.let { setFreeBytes(it) }
            }.build())
        }
        o.obj("queue")?.let { q ->
            setQueue(HubQueueStatus.newBuilder().apply {
                q.bool("paused")?.let { setPaused(it) }
                q.str("pausedBy")?.let { setPausedBy(it) }
                q.long("pausedAt")?.let { setPausedAt(it) }
                q.int("length")?.let { setLength(it) }
                q.str("runningJobId")?.let { setRunningJobId(it) }
                q.str("runningRoute")?.let { setRunningRoute(it) }
            }.build())
        }
        o.obj("profile")?.let { setProfile(decodeHubProfile(it)) }
        o.obj("window")?.let { setWindow(decodeWindowStatus(it)) }
        o.obj("ups")?.let { u ->
            setUps(UpsStatus.newBuilder().apply {
                u.bool("present")?.let { setPresent(it) }
                u.bool("onBattery")?.let { setOnBattery(it) }
                u.int("percent")?.let { setPercent(it) }
                u.int("minutesLeft")?.let { setMinutesLeft(it) }
                u.enumVal("state", UpsState::valueOf)?.let { setState(it) }
            }.build())
        }
        o.obj("killSwitch")?.let { k ->
            setKillSwitch(KillSwitchStatus.newBuilder().apply {
                k.bool("on")?.let { setOn(it) }
                k.str("scope")?.let { setScope(it) }
                k.bool("includeBuildIntake")?.let { setIncludeBuildIntake(it) }
            }.build())
        }
        o.bool("recovering")?.let { setRecovering(it) }
        o.obj("alerts")?.let { setAlerts(decodeAlertCounts(it)) }
        o.obj("onDuty")?.let { setOnDuty(decodeOnDutyNow(it)) }
    }.build()

    private fun decodeAlert(o: JsonObject): Alert = Alert.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("kind")?.let { setKind(it) }
        o.enumVal("severity", AlertSeverity::valueOf)?.let { setSeverity(it) }
        o.enumVal("state", AlertState::valueOf)?.let { setState(it) }
        o.str("source")?.let { setSource(it) }
        o.str("subjectRef")?.let { setSubjectRef(it) }
        o.str("titleKey")?.let { setTitleKey(it) }
        putAllParams(o.strMap("params"))
        o.long("createdAt")?.let { setCreatedAt(it) }
        o.long("lastSeenAt")?.let { setLastSeenAt(it) }
        o.int("count")?.let { setCount(it) }
        o.obj("routedTo")?.let { setRoutedTo(decodeMemberRef(it)) }
        o.int("escalationLevel")?.let { setEscalationLevel(it) }
        o.obj("assignedTo")?.let { setAssignedTo(decodeMemberRef(it)) }
        o.obj("ackedBy")?.let { setAckedBy(decodeMemberRef(it)) }
        o.long("ackedAt")?.let { setAckedAt(it) }
        o.obj("resolvedBy")?.let { setResolvedBy(decodeMemberRef(it)) }
        o.long("resolvedAt")?.let { setResolvedAt(it) }
        o.str("note")?.let { setNote(it) }
        o.str("dedupeKey")?.let { setDedupeKey(it) }
    }.build()

    private fun decodeBuildNode(o: JsonObject): BuildNode = BuildNode.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("name")?.let { setName(it) }
        o.enumVal("os", NodeOs::valueOf)?.let { setOs(it) }
        o.str("arch")?.let { setArch(it) }
        o.obj("owner")?.let { setOwner(decodeMemberRef(it)) }
        o.enumVal("state", NodeState::valueOf)?.let { setState(it) }
        addAllCapabilities(o.strList("capabilities"))
        addAllLabels(o.strList("labels"))
        addAllPinnedKinds(o.enumList("pinnedKinds", JobKind::valueOf))
        o.bool("trustedSigning")?.let { setTrustedSigning(it) }
        o.bool("overflow")?.let { setOverflow(it) }
        o.bool("enabled")?.let { setEnabled(it) }
        o.obj("resources")?.let { r ->
            setResources(NodeResources.newBuilder().apply {
                r.int("cpuCores")?.let { setCpuCores(it) }
                r.long("memBytes")?.let { setMemBytes(it) }
                r.long("diskFreeBytes")?.let { setDiskFreeBytes(it) }
                r.long("diskTotalBytes")?.let { setDiskTotalBytes(it) }
                r.dbl("load1")?.let { setLoad1(it) }
                r.long("nodeTimeMs")?.let { setNodeTimeMs(it) }
            }.build())
        }
        o.long("lastSeenAt")?.let { setLastSeenAt(it) }
        o.str("version")?.let { setVersion(it) }
        o.long("certNotAfter")?.let { setCertNotAfter(it) }
        o.str("runningJobId")?.let { setRunningJobId(it) }
        addAllChecks(o.objList("checks").map { c ->
            NodeCheck.newBuilder().apply {
                c.str("key")?.let { setKey(it) }
                c.enumVal("state", CheckState::valueOf)?.let { setState(it) }
                c.str("detailKey")?.let { setDetailKey(it) }
                putAllArgs(c.strMap("args"))
                c.long("at")?.let { setAt(it) }
            }.build()
        })
        o.int("setupStep")?.let { setSetupStep(it) }
        o.long("clockSkewMs")?.let { setClockSkewMs(it) }
        addAllHealth(o.strList("health"))
        o.str("registeredBy")?.let { setRegisteredBy(it) }
        o.long("createdAt")?.let { setCreatedAt(it) }
        o.long("versionRow")?.let { setVersionRow(it) }
    }.build()

    private fun decodeTwoPersonRequest(o: JsonObject): TwoPersonRequest = TwoPersonRequest.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.enumVal("action", TwoPersonAction::valueOf)?.let { setAction(it) }
        o.str("target")?.let { setTarget(it) }
        o.str("summary")?.let { setSummary(it) }
        o.obj("initiator")?.let { setInitiator(decodeMemberRef(it)) }
        o.long("initiatedAt")?.let { setInitiatedAt(it) }
        o.long("expiresAt")?.let { setExpiresAt(it) }
        o.bool("needsSuperAdmin")?.let { setNeedsSuperAdmin(it) }
        o.enumVal("state", TwoPersonState::valueOf)?.let { setState(it) }
        o.obj("second")?.let { setSecond(decodeMemberRef(it)) }
        o.long("secondAt")?.let { setSecondAt(it) }
        o.long("soloDueAt")?.let { setSoloDueAt(it) }
        o.str("result")?.let { setResult(it) }
    }.build()

    private fun decodeHandoverItem(o: JsonObject): HandoverItem = HandoverItem.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("handoverId")?.let { setHandoverId(it) }
        o.enumVal("kind", HandoverItemKind::valueOf)?.let { setKind(it) }
        o.str("ref")?.let { setRef(it) }
        o.str("summary")?.let { setSummary(it) }
        o.obj("suggestedTo")?.let { setSuggestedTo(decodeMemberRef(it)) }
        o.enumVal("state", HandoverItemState::valueOf)?.let { setState(it) }
        o.obj("resolvedTo")?.let { setResolvedTo(decodeMemberRef(it)) }
        o.str("resolvedBy")?.let { setResolvedBy(it) }
        o.long("resolvedAt")?.let { setResolvedAt(it) }
        o.str("note")?.let { setNote(it) }
    }.build()

    private fun decodeTestResult(o: JsonObject): TestResult = TestResult.newBuilder().apply {
        o.str("testId")?.let { setTestId(it) }
        o.enumVal("state", TestState::valueOf)?.let { setState(it) }
        addAllChecks(o.objList("checks").map { c ->
            TestCheck.newBuilder().apply {
                c.str("key")?.let { setKey(it) }
                c.enumVal("state", CheckState::valueOf)?.let { setState(it) }
                c.str("errorText")?.let { setErrorText(it) }
                c.long("durationMs")?.let { setDurationMs(it) }
                putAllFacts(c.strMap("facts"))
            }.build()
        })
        o.long("startedAt")?.let { setStartedAt(it) }
        o.long("endedAt")?.let { setEndedAt(it) }
        o.str("summary")?.let { setSummary(it) }
    }.build()

    private fun decodeBackupTarget(o: JsonObject): BackupTarget = BackupTarget.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("name")?.let { setName(it) }
        o.enumVal("kind", BackupTargetKind::valueOf)?.let { setKind(it) }
        o.bool("secretSet")?.let { setSecretSet(it) }
        addAllExtraRecipients(o.strList("extraRecipients"))
        o.bool("enabled")?.let { setEnabled(it) }
        o.obj("lastTest")?.let { setLastTest(decodeTestResult(it)) }
        o.long("lastBackupAt")?.let { setLastBackupAt(it) }
        o.obj("lastRestoreTest")?.let { setLastRestoreTest(decodeTestResult(it)) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeCloudRunner(o: JsonObject): CloudRunner = CloudRunner.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("name")?.let { setName(it) }
        o.enumVal("provider", CloudRunnerProvider::valueOf)?.let { setProvider(it) }
        o.str("repository")?.let { setRepository(it) }
        addAllLabels(o.strList("labels"))
        o.bool("secretSet")?.let { setSecretSet(it) }
        o.str("costPerMinuteNote")?.let { setCostPerMinuteNote(it) }
        o.long("spendCapMicro")?.let { setSpendCapMicro(it) }
        o.long("spendMonthMicro")?.let { setSpendMonthMicro(it) }
        o.bool("enabled")?.let { setEnabled(it) }
        o.obj("lastTest")?.let { setLastTest(decodeTestResult(it)) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeWindowsSigningProvider(o: JsonObject): WindowsSigningProvider =
        WindowsSigningProvider.newBuilder().apply {
            o.enumVal("provider", WindowsSigningProviderKind::valueOf)?.let { setProvider(it) }
            o.str("labelKey")?.let { setLabelKey(it) }
            o.str("publisherSubject")?.let { setPublisherSubject(it) }
            o.long("certExpiresAt")?.let { setCertExpiresAt(it) }
            o.obj("lastTest")?.let { setLastTest(decodeTestResult(it)) }
            o.obj("config")?.let { c ->
                setConfig(WindowsSigningConfig.newBuilder().apply {
                    c.str("pfxDevinfoPath")?.let { setPfxDevinfoPath(it) }
                    c.str("thumbprint")?.let { setThumbprint(it) }
                    c.str("timestampUrl")?.let { setTimestampUrl(it) }
                    c.str("externalEndpoint")?.let { setExternalEndpoint(it) }
                    c.str("externalSecretRef")?.let { setExternalSecretRef(it) }
                }.build())
            }
            o.long("version")?.let { setVersion(it) }
        }.build()

    private fun decodeDeveloperAccount(o: JsonObject): DeveloperAccount = DeveloperAccount.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.enumVal("platform", DeveloperPlatform::valueOf)?.let { setPlatform(it) }
        o.str("accountKey")?.let { setAccountKey(it) }
        o.enumVal("status", DeveloperAccountStatus::valueOf)?.let { setStatus(it) }
        o.obj("lastCheck")?.let { setLastCheck(decodeTestResult(it)) }
        o.obj("confirmedBy")?.let { setConfirmedBy(decodeMemberRef(it)) }
        o.long("confirmedAt")?.let { setConfirmedAt(it) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeDevinfoRemote(o: JsonObject): DevinfoRemote = DevinfoRemote.newBuilder().apply {
        o.str("url")?.let { setUrl(it) }
        o.enumVal("authKind", GitAuthKind::valueOf)?.let { setAuthKind(it) }
        o.bool("secretSet")?.let { setSecretSet(it) }
        o.str("sshPublicKey")?.let { setSshPublicKey(it) }
        o.str("hostKeyFingerprint")?.let { setHostKeyFingerprint(it) }
        o.obj("teamMirror")?.let { tm ->
            setTeamMirror(TeamMirror.newBuilder().apply {
                tm.bool("enabled")?.let { setEnabled(it) }
                tm.str("org")?.let { setOrg(it) }
                tm.str("team")?.let { setTeam(it) }
            }.build())
        }
        addAllDriftLines(o.strList("driftLines"))
        o.long("driftReportedAt")?.let { setDriftReportedAt(it) }
        o.obj("lastTest")?.let { setLastTest(decodeTestResult(it)) }
        o.long("version")?.let { setVersion(it) }
    }.build()

    private fun decodeChecklistRun(o: JsonObject): ChecklistRun = ChecklistRun.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.enumVal("kind", ChecklistKind::valueOf)?.let { setKind(it) }
        o.str("subject")?.let { setSubject(it) }
        o.obj("startedBy")?.let { setStartedBy(decodeMemberRef(it)) }
        o.long("startedAt")?.let { setStartedAt(it) }
        o.enumVal("status", ChecklistRunStatus::valueOf)?.let { setStatus(it) }
        o.long("endedAt")?.let { setEndedAt(it) }
        addAllSteps(o.objList("steps").map { st ->
            ChecklistStep.newBuilder().apply {
                st.str("runId")?.let { setRunId(it) }
                st.int("index")?.let { setIndex(it) }
                st.str("key")?.let { setKey(it) }
                st.enumVal("status", ChecklistStepStatus::valueOf)?.let { setStatus(it) }
                st.str("descriptionKey")?.let { setDescriptionKey(it) }
                addAllLinks(st.objList("links").map { l ->
                    ChecklistLink.newBuilder().apply {
                        l.str("titleKey")?.let { setTitleKey(it) }
                        l.str("url")?.let { setUrl(it) }
                    }.build()
                })
                st.str("command")?.let { setCommand(it) }
                st.str("detail")?.let { setDetail(it) }
                st.bool("autoDetected")?.let { setAutoDetected(it) }
                st.bool("required")?.let { setRequired(it) }
                st.long("updatedAt")?.let { setUpdatedAt(it) }
            }.build()
        })
    }.build()

    private fun decodeDevinfoPin(o: JsonObject): DevinfoPin = DevinfoPin.newBuilder().apply {
        o.str("commitSha")?.let { setCommitSha(it) }
        o.obj("pinnedBy")?.let { setPinnedBy(decodeMemberRef(it)) }
        o.long("pinnedAt")?.let { setPinnedAt(it) }
        o.str("verifyJobId")?.let { setVerifyJobId(it) }
    }.build()

    private fun decodeCredentialExpiry(o: JsonObject): CredentialExpiry = CredentialExpiry.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("kind")?.let { setKind(it) }
        o.str("path")?.let { setPath(it) }
        o.str("appKey")?.let { setAppKey(it) }
        o.enumVal("platform", AppPlatform::valueOf)?.let { setPlatform(it) }
        o.long("expiresAt")?.let { setExpiresAt(it) }
        o.enumVal("level", ExpiryLevel::valueOf)?.let { setLevel(it) }
    }.build()

    private fun decodeSigningEvent(o: JsonObject): SigningEvent = SigningEvent.newBuilder().apply {
        o.str("id")?.let { setId(it) }
        o.str("jobId")?.let { setJobId(it) }
        o.obj("initiator")?.let { setInitiator(decodeMemberRef(it)) }
        o.str("commitSha")?.let { setCommitSha(it) }
        addAllFiles(o.strList("files"))
        o.str("purpose")?.let { setPurpose(it) }
        o.str("result")?.let { setResult(it) }
        o.long("at")?.let { setAt(it) }
    }.build()

    private fun decodeWallThread(o: JsonObject): WallThread = WallThread.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        o.str("projectId")?.let { setProjectId(it) }
        o.str("title")?.let { setTitle(it) }
        o.str("status")?.let { setStatus(it) }
        addAllActiveMemberNames(o.strList("activeMemberNames"))
        addAllRecent(o.objList("recent").map { l ->
            WallLine.newBuilder().apply {
                l.str("senderName")?.let { setSenderName(it) }
                l.str("text")?.let { setText(it) }
                l.long("at")?.let { setAt(it) }
                l.bool("isAgent")?.let { setIsAgent(it) }
            }.build()
        })
        o.long("updatedAt")?.let { setUpdatedAt(it) }
    }.build()

    private fun decodeWallQueue(o: JsonObject): WallQueue = WallQueue.newBuilder().apply {
        o.int("length")?.let { setLength(it) }
        o.str("runningJobId")?.let { setRunningJobId(it) }
        o.str("runningTitle")?.let { setRunningTitle(it) }
        o.str("runningRouteLabel")?.let { setRunningRouteLabel(it) }
        addAllLogTail(o.strList("logTail"))
        o.str("heavyWindowStart")?.let { setHeavyWindowStart(it) }
        o.str("heavyWindowEnd")?.let { setHeavyWindowEnd(it) }
        o.bool("heavyWindowActive")?.let { setHeavyWindowActive(it) }
        o.str("runNowByName")?.let { setRunNowByName(it) }
        o.long("runNowAt")?.let { setRunNowAt(it) }
    }.build()

    private fun decodeWallProject(o: JsonObject): WallProject = WallProject.newBuilder().apply {
        o.str("projectId")?.let { setProjectId(it) }
        o.str("name")?.let { setName(it) }
        o.str("stage")?.let { setStage(it) }
        o.int("openThreads")?.let { setOpenThreads(it) }
        o.int("runningTurns")?.let { setRunningTurns(it) }
    }.build()

    // ---------- Event payload wrappers ----------

    private fun decodeMessagePayload(o: JsonObject): MessagePayload = MessagePayload.newBuilder().apply {
        o.obj("message")?.let { setMessage(decodeMessage(it)) }
        o.str("by")?.let { setBy(it) }
    }.build()

    private fun decodeQueueChanged(o: JsonObject): QueueChanged = QueueChanged.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        addAllMessageIds(o.strList("messageIds"))
    }.build()

    private fun decodeTurnPayload(o: JsonObject): TurnPayload = TurnPayload.newBuilder().apply {
        o.obj("turn")?.let { setTurn(decodeTurn(it)) }
    }.build()

    private fun decodeTurnWaiting(o: JsonObject): TurnWaiting = TurnWaiting.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.str("reason")?.let { setReason(it) }
        o.obj("detail")?.let { d ->
            setDetail(TurnWaitingDetail.newBuilder().apply {
                d.long("windowEndAt")?.let { setWindowEndAt(it) }
                d.long("windowStartAt")?.let { setWindowStartAt(it) }
                d.long("etaAt")?.let { setEtaAt(it) }
                d.long("expectedDurationS")?.let { setExpectedDurationS(it) }
                d.int("nAhead")?.let { setNAhead(it) }
                d.str("startedByName")?.let { setStartedByName(it) }
                d.str("actionKey")?.let { setActionKey(it) }
                d.str("lockResource")?.let { setLockResource(it) }
                d.str("jobId")?.let { setJobId(it) }
            }.build())
        }
    }.build()

    private fun decodeAgentText(o: JsonObject): AgentText = AgentText.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.str("itemId")?.let { setItemId(it) }
        o.str("text")?.let { setText(it) }
        o.str("messageId")?.let { setMessageId(it) }
    }.build()

    private fun decodeAgentPlan(o: JsonObject): AgentPlan = AgentPlan.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        addAllSteps(o.objList("steps").map { s ->
            PlanStep.newBuilder().apply {
                s.str("title")?.let { setTitle(it) }
                s.str("state")?.let { setState(it) }
            }.build()
        })
    }.build()

    private fun decodeAgentTool(o: JsonObject): AgentTool = AgentTool.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.str("callId")?.let { setCallId(it) }
        o.str("tool")?.let { setTool(it) }
        o.str("title")?.let { setTitle(it) }
        o.str("inputSummary")?.let { setInputSummary(it) }
        o.str("outputSummary")?.let { setOutputSummary(it) }
        o.str("state")?.let { setState(it) }
        o.int("exitCode")?.let { setExitCode(it) }
    }.build()

    private fun decodeAgentTerminalOutput(o: JsonObject): AgentTerminalOutput =
        AgentTerminalOutput.newBuilder().apply {
            o.str("turnId")?.let { setTurnId(it) }
            o.str("callId")?.let { setCallId(it) }
            o.bytes("data")?.let { setData(it) }
        }.build()

    private fun decodeAgentFileChanged(o: JsonObject): AgentFileChanged = AgentFileChanged.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.str("path")?.let { setPath(it) }
        o.str("change")?.let { setChange(it) }
        o.int("additions")?.let { setAdditions(it) }
        o.int("deletions")?.let { setDeletions(it) }
    }.build()

    private fun decodeAgentUsage(o: JsonObject): AgentUsage = AgentUsage.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.long("tokensIn")?.let { setTokensIn(it) }
        o.long("tokensOut")?.let { setTokensOut(it) }
        o.long("costMicro")?.let { setCostMicro(it) }
    }.build()

    private fun decodeAgentQuestion(o: JsonObject): AgentQuestion = AgentQuestion.newBuilder().apply {
        o.str("turnId")?.let { setTurnId(it) }
        o.str("question")?.let { setQuestion(it) }
        addAllOptions(o.strList("options"))
    }.build()

    private fun decodeApprovalPayload(o: JsonObject): ApprovalPayload = ApprovalPayload.newBuilder().apply {
        o.str("approvalId")?.let { setApprovalId(it) }
        o.str("category")?.let { setCategory(it) }
        o.str("state")?.let { setState(it) }
        o.str("feishuInstance")?.let { setFeishuInstance(it) }
        o.long("deadline")?.let { setDeadline(it) }
        o.str("summary")?.let { setSummary(it) }
    }.build()

    private fun decodeBuildJobPayload(o: JsonObject): BuildJobPayload = BuildJobPayload.newBuilder().apply {
        o.obj("job")?.let { setJob(decodeBuildJob(it)) }
        o.int("position")?.let { setPosition(it) }
        o.long("etaAt")?.let { setEtaAt(it) }
        o.obj("route")?.let { setRoute(decodeRoute(it)) }
        o.int("percent")?.let { setPercent(it) }
        o.str("label")?.let { setLabel(it) }
        o.str("summary")?.let { setSummary(it) }
    }.build()

    private fun decodeLockPayload(o: JsonObject): LockPayload = LockPayload.newBuilder().apply {
        o.str("resource")?.let { setResource(it) }
        o.str("holderTurnId")?.let { setHolderTurnId(it) }
        o.long("fencingToken")?.let { setFencingToken(it) }
        o.str("waitingTurnId")?.let { setWaitingTurnId(it) }
    }.build()

    private fun decodeSideEffectPayload(o: JsonObject): SideEffectPayload = SideEffectPayload.newBuilder().apply {
        o.obj("sideEffect")?.let { setSideEffect(decodeSideEffect(it)) }
    }.build()

    private fun decodeCatchUpPayload(o: JsonObject): CatchUpPayload = CatchUpPayload.newBuilder().apply {
        o.obj("card")?.let { setCard(decodeCatchUpCard(it)) }
    }.build()

    private fun decodeReactionChanged(o: JsonObject): ReactionChanged = ReactionChanged.newBuilder().apply {
        o.str("messageId")?.let { setMessageId(it) }
        addAllReactions(o.objList("reactions").map(::decodeReaction))
    }.build()

    private fun decodeDecisionPayload(o: JsonObject): DecisionPayload = DecisionPayload.newBuilder().apply {
        o.obj("decision")?.let { d ->
            setDecision(Decision.newBuilder().apply {
                d.str("id")?.let { setId(it) }
                d.str("threadId")?.let { setThreadId(it) }
                d.str("messageId")?.let { setMessageId(it) }
                d.str("what")?.let { setWhat(it) }
                d.str("why")?.let { setWhy(it) }
                d.str("who")?.let { setWho(it) }
                d.long("at")?.let { setAt(it) }
            }.build())
        }
    }.build()

    private fun decodeThreadPayload(o: JsonObject): ThreadPayload = ThreadPayload.newBuilder().apply {
        o.obj("thread")?.let { setThread(decodeThread(it)) }
    }.build()

    private fun decodeThreadInterrupted(o: JsonObject): ThreadInterrupted = ThreadInterrupted.newBuilder().apply {
        o.str("threadId")?.let { setThreadId(it) }
        addAllConfirmed(o.strList("confirmed"))
        addAllUncertain(o.strList("uncertain"))
    }.build()

    private fun decodeSignOffPayload(o: JsonObject): SignOffPayload = SignOffPayload.newBuilder().apply {
        o.obj("request")?.let { setRequest(decodeSignOffRequest(it)) }
    }.build()

    private fun decodeBacklogPayload(o: JsonObject): BacklogPayload = BacklogPayload.newBuilder().apply {
        o.obj("item")?.let { setItem(decodeBacklogItem(it)) }
    }.build()

    private fun decodeBoardCardPayload(o: JsonObject): BoardCardPayload = BoardCardPayload.newBuilder().apply {
        o.obj("card")?.let { setCard(decodeBoardCard(it)) }
    }.build()

    private fun decodeDailyLogPayload(o: JsonObject): DailyLogPayload = DailyLogPayload.newBuilder().apply {
        o.obj("entry")?.let { setEntry(decodeDailyLogEntry(it)) }
    }.build()

    private fun decodeBuildqChanged(o: JsonObject): BuildqChanged = BuildqChanged.newBuilder().apply {
        addAllJobs(o.objList("jobs").map(::decodeBuildJob))
        o.obj("status")?.let { setStatus(decodeQueueStatus(it)) }
    }.build()

    private fun decodeBuildJobRouted(o: JsonObject): BuildJobRouted = BuildJobRouted.newBuilder().apply {
        o.str("jobId")?.let { setJobId(it) }
        o.obj("route")?.let { setRoute(decodeRoute(it)) }
        o.str("node")?.let { setNode(it) }
        o.bool("nodeRequired")?.let { setNodeRequired(it) }
    }.build()

    private fun decodeManualWindowPayload(o: JsonObject): ManualWindowPayload =
        ManualWindowPayload.newBuilder().apply {
            o.obj("manualWindow")?.let { setManualWindow(decodeManualWindow(it)) }
        }.build()

    private fun decodeJobLogPayload(o: JsonObject): JobLogPayload = JobLogPayload.newBuilder().apply {
        o.str("jobId")?.let { setJobId(it) }
        o.long("offset")?.let { setOffset(it) }
        o.bytes("data")?.let { setData(it) }
    }.build()

    private fun decodePrivacyNoticePublished(o: JsonObject): PrivacyNoticePublished =
        PrivacyNoticePublished.newBuilder().apply {
            o.int("version")?.let { setVersion(it) }
        }.build()

    private fun decodeAlertRouted(o: JsonObject): AlertRouted = AlertRouted.newBuilder().apply {
        o.str("alertId")?.let { setAlertId(it) }
        o.int("escalationLevel")?.let { setEscalationLevel(it) }
    }.build()

    private fun decodeListChanged(o: JsonObject): ListChanged = ListChanged.newBuilder().apply {
        o.int("count")?.let { setCount(it) }
    }.build()

    private fun decodeFlagsChanged(o: JsonObject): FlagsChanged = FlagsChanged.newBuilder().apply {
        putAllFlags(o.boolMap("flags"))
    }.build()

    private fun decodeNotificationPayload(o: JsonObject): NotificationPayload =
        NotificationPayload.newBuilder().apply {
            o.obj("notification")?.let { setNotification(decodeNotification(it)) }
        }.build()

    private fun decodeHubProfilePayload(o: JsonObject): HubProfilePayload = HubProfilePayload.newBuilder().apply {
        o.obj("profile")?.let { setProfile(decodeHubProfile(it)) }
    }.build()

    private fun decodeHubGuard(o: JsonObject): HubGuard = HubGuard.newBuilder().apply {
        o.str("guard")?.let { setGuard(it) }
        o.str("level")?.let { setLevel(it) }
        o.str("detail")?.let { setDetail(it) }
    }.build()

    private fun decodeHubWindowPayload(o: JsonObject): HubWindowPayload = HubWindowPayload.newBuilder().apply {
        o.obj("window")?.let { setWindow(decodeWindowStatus(it)) }
        o.str("manualBy")?.let { setManualBy(it) }
        o.long("manualAt")?.let { setManualAt(it) }
    }.build()

    private fun decodeNodeStatePayload(o: JsonObject): NodeStatePayload = NodeStatePayload.newBuilder().apply {
        o.obj("node")?.let { setNode(decodeBuildNode(it)) }
    }.build()

    private fun decodeScheduleMissed(o: JsonObject): ScheduleMissed = ScheduleMissed.newBuilder().apply {
        o.obj("job")?.let { j ->
            setJob(MissedJobRef.newBuilder().apply {
                j.str("job")?.let { setJob(it) }
                j.long("dueAt")?.let { setDueAt(it) }
                j.str("reason")?.let { setReason(it) }
            }.build())
        }
    }.build()

    private fun decodeAlertPayload(o: JsonObject): AlertPayload = AlertPayload.newBuilder().apply {
        o.obj("alert")?.let { setAlert(decodeAlert(it)) }
        o.str("by")?.let { setBy(it) }
        o.enumVal("clientKind", ClientKind::valueOf)?.let { setClientKind(it) }
        o.obj("openCounts")?.let { setOpenCounts(decodeAlertCounts(it)) }
    }.build()

    private fun decodeOnDutyChanged(o: JsonObject): OnDutyChanged = OnDutyChanged.newBuilder().apply {
        o.str("rosterId")?.let { setRosterId(it) }
        o.obj("onDuty")?.let { setOnDuty(decodeOnDutyNow(it)) }
    }.build()

    private fun decodeMemberPayload(o: JsonObject): MemberPayload = MemberPayload.newBuilder().apply {
        o.obj("member")?.let { setMember(decodeMember(it)) }
        o.str("by")?.let { setBy(it) }
    }.build()

    private fun decodeRolePayload(o: JsonObject): RolePayload = RolePayload.newBuilder().apply {
        o.obj("grant")?.let { setGrant(decodeRoleGrant(it)) }
        o.str("by")?.let { setBy(it) }
    }.build()

    private fun decodeOwnershipPayload(o: JsonObject): OwnershipPayload = OwnershipPayload.newBuilder().apply {
        o.obj("transfer")?.let { setTransfer(decodeOwnershipTransfer(it)) }
    }.build()

    private fun decodeHandoverPayload(o: JsonObject): HandoverPayload = HandoverPayload.newBuilder().apply {
        o.str("handoverId")?.let { setHandoverId(it) }
        o.str("memberId")?.let { setMemberId(it) }
        o.obj("item")?.let { setItem(decodeHandoverItem(it)) }
        o.int("openItems")?.let { setOpenItems(it) }
    }.build()

    private fun decodeTwoPersonPayload(o: JsonObject): TwoPersonPayload = TwoPersonPayload.newBuilder().apply {
        o.obj("request")?.let { setRequest(decodeTwoPersonRequest(it)) }
    }.build()

    private fun decodeWindowChanged(o: JsonObject): WindowChanged = WindowChanged.newBuilder().apply {
        o.obj("setting")?.let { s ->
            setSetting(ExclusiveWindowSetting.newBuilder().apply {
                s.bool("enabled")?.let { setEnabled(it) }
                s.str("start")?.let { setStart(it) }
                s.str("end")?.let { setEnd(it) }
                addAllDays(s.strList("days"))
                s.str("tz")?.let { setTz(it) }
            }.build())
        }
        o.long("version")?.let { setVersion(it) }
        o.str("by")?.let { setBy(it) }
        putAllDerivedTimes(o.strMap("derivedTimes"))
    }.build()

    private fun decodeStorageStatus(o: JsonObject): StorageStatus = StorageStatus.newBuilder().apply {
        o.enumVal("archiveStatus", ArchiveRemoteStatus::valueOf)?.let { setArchiveStatus(it) }
        o.long("lastPushAt")?.let { setLastPushAt(it) }
        o.long("lagSeconds")?.let { setLagSeconds(it) }
        addAllTargets(o.objList("targets").map(::decodeBackupTarget))
    }.build()

    private fun decodeTestPayload(o: JsonObject): TestPayload = TestPayload.newBuilder().apply {
        o.str("testId")?.let { setTestId(it) }
        o.str("kind")?.let { setKind(it) }
        o.str("subjectId")?.let { setSubjectId(it) }
        o.obj("result")?.let { setResult(decodeTestResult(it)) }
    }.build()

    private fun decodeCloudRunnerPayload(o: JsonObject): CloudRunnerPayload = CloudRunnerPayload.newBuilder().apply {
        o.obj("runner")?.let { setRunner(decodeCloudRunner(it)) }
    }.build()

    private fun decodeSettingChanged(o: JsonObject): SettingChanged = SettingChanged.newBuilder().apply {
        o.str("key")?.let { setKey(it) }
        o.enumVal("scope", SettingScope::valueOf)?.let { setScope(it) }
        o.str("oldJson")?.let { setOldJson(it) }
        o.str("newJson")?.let { setNewJson(it) }
        o.long("version")?.let { setVersion(it) }
        o.str("by")?.let { setBy(it) }
    }.build()

    private fun decodePrivacyAcked(o: JsonObject): PrivacyAcked = PrivacyAcked.newBuilder().apply {
        o.str("memberId")?.let { setMemberId(it) }
        o.int("version")?.let { setVersion(it) }
        o.str("client")?.let { setClient(it) }
        o.str("deviceId")?.let { setDeviceId(it) }
    }.build()

    private fun decodeWindowsProviderPayload(o: JsonObject): WindowsProviderPayload =
        WindowsProviderPayload.newBuilder().apply {
            o.obj("provider")?.let { setProvider(decodeWindowsSigningProvider(it)) }
            o.str("by")?.let { setBy(it) }
        }.build()

    private fun decodeDeveloperAccountPayload(o: JsonObject): DeveloperAccountPayload =
        DeveloperAccountPayload.newBuilder().apply {
            o.obj("account")?.let { setAccount(decodeDeveloperAccount(it)) }
        }.build()

    private fun decodeDevinfoRemotePayload(o: JsonObject): DevinfoRemotePayload =
        DevinfoRemotePayload.newBuilder().apply {
            o.obj("remote")?.let { setRemote(decodeDevinfoRemote(it)) }
        }.build()

    private fun decodeChecklistPayload(o: JsonObject): ChecklistPayload = ChecklistPayload.newBuilder().apply {
        o.obj("run")?.let { setRun(decodeChecklistRun(it)) }
    }.build()

    private fun decodeSigningEventPayload(o: JsonObject): SigningEventPayload =
        SigningEventPayload.newBuilder().apply {
            o.obj("event")?.let { setEvent(decodeSigningEvent(it)) }
        }.build()

    private fun decodeSigningExpiryAlert(o: JsonObject): SigningExpiryAlert =
        SigningExpiryAlert.newBuilder().apply {
            o.obj("credential")?.let { setCredential(decodeCredentialExpiry(it)) }
        }.build()

    private fun decodeTeamChanged(o: JsonObject): TeamChanged = TeamChanged.newBuilder().apply {
        o.str("date")?.let { setDate(it) }
    }.build()

    // ---------- JSON primitive accessors (proto3-JSON compliant) ----------

    private fun JsonObject.obj(key: String): JsonObject? =
        (this[key] as? JsonObject)

    private fun JsonObject.str(key: String): String? {
        val el = this[key] ?: return null
        if (el is JsonNull) return null
        return el.jsonPrimitive.contentOrNull
    }

    private fun JsonObject.long(key: String): Long? {
        val el = this[key] ?: return null
        if (el is JsonNull) return null
        val p = el.jsonPrimitive
        return p.longOrNull ?: p.contentOrNull?.toLongOrNull()
    }

    private fun JsonObject.int(key: String): Int? {
        val el = this[key] ?: return null
        if (el is JsonNull) return null
        val p = el.jsonPrimitive
        return p.intOrNull ?: p.contentOrNull?.toIntOrNull()
    }

    private fun JsonObject.dbl(key: String): Double? {
        val el = this[key] ?: return null
        if (el is JsonNull) return null
        val p = el.jsonPrimitive
        return p.doubleOrNull ?: p.contentOrNull?.toDoubleOrNull()
    }

    private fun JsonObject.bool(key: String): Boolean? {
        val el = this[key] ?: return null
        if (el is JsonNull) return null
        return el.jsonPrimitive.booleanOrNull
    }

    private fun JsonObject.bytes(key: String): ByteString? {
        val raw = str(key) ?: return null
        if (raw.isEmpty()) return ByteString.EMPTY
        val decoded = runCatching { Base64.getDecoder().decode(raw) }
            .recoverCatching { Base64.getUrlDecoder().decode(raw) }
            .getOrDefault(ByteArray(0))
        return ByteString.copyFrom(decoded)
    }

    private fun JsonObject.strList(key: String): List<String> =
        (this[key] as? JsonArray)?.mapNotNull { it.jsonPrimitive.contentOrNull } ?: emptyList()

    private fun JsonObject.longList(key: String): List<Long> =
        (this[key] as? JsonArray)?.mapNotNull {
            val p = it.jsonPrimitive
            p.longOrNull ?: p.contentOrNull?.toLongOrNull()
        } ?: emptyList()

    private fun JsonObject.objList(key: String): List<JsonObject> =
        (this[key] as? JsonArray)?.mapNotNull { it as? JsonObject } ?: emptyList()

    private fun JsonObject.strMap(key: String): Map<String, String> {
        val obj = this[key] as? JsonObject ?: return emptyMap()
        return obj.entries.mapNotNull { (k, v) ->
            if (v is JsonNull) null else v.jsonPrimitive.contentOrNull?.let { k to it }
        }.toMap()
    }

    private fun JsonObject.boolMap(key: String): Map<String, Boolean> {
        val obj = this[key] as? JsonObject ?: return emptyMap()
        return obj.entries.mapNotNull { (k, v) ->
            if (v is JsonNull) null else v.jsonPrimitive.booleanOrNull?.let { k to it }
        }.toMap()
    }

    private fun <E : Enum<E>> JsonObject.enumVal(key: String, parser: (String) -> E): E? {
        val raw = str(key) ?: return null
        return runCatching { parser(raw) }.getOrNull()
    }

    private fun <E : Enum<E>> JsonObject.enumList(key: String, parser: (String) -> E): List<E> =
        strList(key).mapNotNull { raw -> runCatching { parser(raw) }.getOrNull() }
}
