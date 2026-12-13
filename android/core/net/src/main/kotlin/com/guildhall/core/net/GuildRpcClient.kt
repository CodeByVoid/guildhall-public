package com.guildhall.core.net

import com.connectrpc.Headers
import com.connectrpc.ProtocolClientConfig
import com.connectrpc.ResponseMessage
import com.connectrpc.extensions.GoogleJavaLiteProtobufStrategy
import com.connectrpc.impl.ProtocolClient
import com.connectrpc.okhttp.ConnectOkHttpClient
import com.connectrpc.protocols.NetworkProtocol
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.v1.*
import okhttp3.ConnectionPool
import okhttp3.OkHttpClient
import java.util.concurrent.TimeUnit

/**
 * Shared OkHttpClient builder matching Master Plan C31 (HTTP/2, connection pool 5, standard timeouts).
 */
object GuildOkHttpFactory {
    fun create(
        connectTimeoutSeconds: Long = 10L,
        readTimeoutSeconds: Long = 20L,
        writeTimeoutSeconds: Long = 10L,
    ): OkHttpClient = OkHttpClient.Builder()
        .connectionPool(ConnectionPool(5, 5, TimeUnit.MINUTES))
        .connectTimeout(connectTimeoutSeconds, TimeUnit.SECONDS)
        .readTimeout(readTimeoutSeconds, TimeUnit.SECONDS)
        .writeTimeout(writeTimeoutSeconds, TimeUnit.SECONDS)
        .retryOnConnectionFailure(true)
        .build()
}

/**
 * Guild Hall Connect v2 unary RPC client mounted at `<hubBaseUrl>/rpc` (Dev Plan §2.1, §2.3, §10.2).
 *
 * Automatically injects `Authorization: Bearer <token>`, `x-client-kind: android`, and
 * `accept-language`, maps `ConnectException` + `ErrorDetail` into [GuildError], and performs
 * single-flight token refresh once on `unauthenticated/token_expired`.
 */
class GuildRpcClient(
    val hubBaseUrl: String,
    val okHttpClient: OkHttpClient = GuildOkHttpFactory.create(),
    private val tokenManager: SingleFlightTokenManager? = null,
    private val clock: GuildClock = SystemGuildClock,
    private val clientKindHeader: String = "android",
    private val languageProvider: () -> String = { "en" },
) {
    val rpcBaseUrl: String = normalizeRpcUrl(hubBaseUrl)

    val protocolClient: ProtocolClient = ProtocolClient(
        httpClient = ConnectOkHttpClient(okHttpClient),
        config = ProtocolClientConfig(
            host = rpcBaseUrl,
            serializationStrategy = GoogleJavaLiteProtobufStrategy(),
            networkProtocol = NetworkProtocol.CONNECT,
        ),
    )

    val authService: AuthServiceClient = AuthServiceClient(protocolClient)
    val meService: MeServiceClient = MeServiceClient(protocolClient)
    val projectService: ProjectServiceClient = ProjectServiceClient(protocolClient)
    val threadService: ThreadServiceClient = ThreadServiceClient(protocolClient)
    val buildService: BuildServiceClient = BuildServiceClient(protocolClient)
    val runService: RunServiceClient = RunServiceClient(protocolClient)
    val adminService: AdminServiceClient = AdminServiceClient(protocolClient)
    val settingsService: SettingsServiceClient = SettingsServiceClient(protocolClient)
    val backlogService: BacklogServiceClient = BacklogServiceClient(protocolClient)
    val signingService: SigningServiceClient = SigningServiceClient(protocolClient)
    val wallService: WallServiceClient = WallServiceClient(protocolClient)
    val diagnosticsService: DiagnosticsServiceClient = DiagnosticsServiceClient(protocolClient)
    val setupService: SetupServiceClient = SetupServiceClient(protocolClient)
    val searchService: SearchServiceClient = SearchServiceClient(protocolClient)
    val notificationService: NotificationServiceClient = NotificationServiceClient(protocolClient)
    val teamService: TeamServiceClient = TeamServiceClient(protocolClient)
    val ledgerService: LedgerServiceClient = LedgerServiceClient(protocolClient)
    val briefService: BriefServiceClient = BriefServiceClient(protocolClient)
    val dailyLogService: DailyLogServiceClient = DailyLogServiceClient(protocolClient)
    val automationService: AutomationServiceClient = AutomationServiceClient(protocolClient)
    val libraryService: LibraryServiceClient = LibraryServiceClient(protocolClient)
    val archiveService: ArchiveServiceClient = ArchiveServiceClient(protocolClient)

    suspend fun defaultHeaders(
        authenticated: Boolean = true,
        extra: Headers = emptyMap(),
    ): Headers {
        val headers = LinkedHashMap<String, List<String>>(extra)
        headers["x-client-kind"] = listOf(clientKindHeader)
        headers["accept-language"] = listOf(languageProvider())
        if (authenticated) {
            val token = tokenManager?.accessToken()
            if (!token.isNullOrEmpty()) {
                headers["authorization"] = listOf("Bearer $token")
            }
        }
        return headers
    }

    suspend fun <T : Any> execute(
        authenticated: Boolean = true,
        extraHeaders: Headers = emptyMap(),
        invoke: suspend (Headers) -> ResponseMessage<T>,
    ): T {
        if (authenticated && tokenManager?.needsProactiveRefresh() == true) {
            runCatching { refreshSessionTokens() }
        }
        val headers = defaultHeaders(authenticated = authenticated, extra = extraHeaders)
        return when (val response = invoke(headers)) {
            is ResponseMessage.Success -> response.message
            is ResponseMessage.Failure -> {
                val guildError = GuildError.fromConnectException(response.cause)
                if (authenticated &&
                    guildError.code == GuildErrorCode.UNAUTHENTICATED &&
                    guildError.reason == ErrorReason.TokenExpired &&
                    tokenManager != null
                ) {
                    refreshSessionTokens()
                    val retryHeaders = defaultHeaders(authenticated = true, extra = extraHeaders)
                    when (val retryResp = invoke(retryHeaders)) {
                        is ResponseMessage.Success -> retryResp.message
                        is ResponseMessage.Failure -> throw GuildError.fromConnectException(retryResp.cause)
                    }
                } else {
                    throw guildError
                }
            }
        }
    }

    private suspend fun refreshSessionTokens(): AuthTokens {
        val manager = requireNotNull(tokenManager)
        return manager.refreshSingleFlight { refreshToken, deviceId ->
            val req = RefreshRequest.newBuilder()
                .setRefreshToken(refreshToken)
                .setDeviceId(deviceId)
                .build()
            val resp = refresh(req)
            val existingMember = manager.currentTokens()?.memberId.orEmpty()
            AuthTokens(
                hubBaseUrl = hubBaseUrl,
                accessToken = resp.accessToken,
                refreshToken = resp.refreshToken,
                deviceId = deviceId,
                memberId = existingMember,
                accessExpiresAtMs = resp.accessExpiresAt,
                issuedAtMs = clock.nowMs(),
            )
        }
    }

    // ---------- Typed convenience RPC methods ----------

    suspend fun startFeishuLogin(req: StartFeishuLoginRequest): StartFeishuLoginResponse =
        execute(authenticated = false) { headers -> authService.startFeishuLogin(req, headers) }

    suspend fun completeLogin(req: CompleteLoginRequest): CompleteLoginResponse =
        execute(authenticated = false) { headers -> authService.completeLogin(req, headers) }

    suspend fun refresh(req: RefreshRequest): RefreshResponse =
        execute(authenticated = false) { headers -> authService.refresh(req, headers) }

    suspend fun logout(): LogoutResponse = execute { headers ->
        authService.logout(
            LogoutRequest.newBuilder().setIdempotencyKey(GuildUUIDv7.generate(clock.nowMs())).build(),
            headers,
        )
    }

    suspend fun getMe(): GetMeResponse = execute { headers ->
        meService.getMe(GetMeRequest.getDefaultInstance(), headers)
    }

    suspend fun getPrivacyNotice(version: Int? = null): GetPrivacyNoticeResponse = execute { headers ->
        val req = GetPrivacyNoticeRequest.newBuilder().apply {
            if (version != null) setVersion(version)
        }.build()
        meService.getPrivacyNotice(req, headers)
    }

    suspend fun ackPrivacyNotice(
        version: Int,
        client: String,
        deviceId: String,
        idempotencyKey: String = GuildUUIDv7.generate(clock.nowMs()),
    ): AckPrivacyNoticeResponse = execute { headers ->
        val req = AckPrivacyNoticeRequest.newBuilder()
            .setIdempotencyKey(idempotencyKey)
            .setVersion(version)
            .setClient(client)
            .setDeviceId(deviceId)
            .build()
        meService.ackPrivacyNotice(req, headers)
    }

    suspend fun setMyCrashReporting(
        enabled: Boolean,
        idempotencyKey: String = GuildUUIDv7.generate(clock.nowMs()),
    ): SetMyCrashReportingResponse = execute { headers ->
        val req = SetMyCrashReportingRequest.newBuilder()
            .setIdempotencyKey(idempotencyKey)
            .setEnabled(enabled)
            .build()
        meService.setMyCrashReporting(req, headers)
    }

    suspend fun getSetupState(): GetSetupStateResponse = execute { headers ->
        setupService.getSetupState(GetSetupStateRequest.getDefaultInstance(), headers)
    }

    suspend fun submitCrashReport(req: SubmitCrashReportRequest): SubmitCrashReportResponse = execute { headers ->
        diagnosticsService.submitCrashReport(req, headers)
    }

    suspend fun sendMessage(req: SendMessageRequest): SendMessageResponse = execute { headers ->
        threadService.sendMessage(req, headers)
    }

    suspend fun listThreads(req: ListThreadsRequest = ListThreadsRequest.getDefaultInstance()): ListThreadsResponse =
        execute { headers -> threadService.listThreads(req, headers) }

    suspend fun getThread(threadId: String): GetThreadResponse = execute { headers ->
        threadService.getThread(GetThreadRequest.newBuilder().setThreadId(threadId).build(), headers)
    }

    suspend fun createThread(req: CreateThreadRequest): CreateThreadResponse = execute { headers ->
        threadService.createThread(req, headers)
    }

    suspend fun branchThread(req: BranchThreadRequest): BranchThreadResponse = execute { headers ->
        threadService.branchThread(req, headers)
    }

    suspend fun renameThread(req: RenameThreadRequest): RenameThreadResponse = execute { headers ->
        threadService.renameThread(req, headers)
    }

    suspend fun markThreadDone(req: MarkDoneRequest): MarkDoneResponse = execute { headers ->
        threadService.markDone(req, headers)
    }

    suspend fun moveThreadToProject(req: MoveToProjectRequest): MoveToProjectResponse = execute { headers ->
        threadService.moveToProject(req, headers)
    }

    suspend fun editQueuedMessage(req: EditQueuedMessageRequest): EditQueuedMessageResponse = execute { headers ->
        threadService.editQueuedMessage(req, headers)
    }

    suspend fun withdrawQueuedMessage(req: WithdrawQueuedMessageRequest): WithdrawQueuedMessageResponse =
        execute { headers -> threadService.withdrawQueuedMessage(req, headers) }

    suspend fun stopTurn(req: StopTurnRequest): StopTurnResponse = execute { headers ->
        threadService.stopTurn(req, headers)
    }

    suspend fun continueThread(req: ContinueRequest): ContinueResponse = execute { headers ->
        threadService.`continue`(req, headers)
    }

    suspend fun restartThread(req: RestartRequest): RestartResponse = execute { headers ->
        threadService.restart(req, headers)
    }

    suspend fun resolveSideEffect(req: ResolveSideEffectRequest): ResolveSideEffectResponse = execute { headers ->
        threadService.resolveSideEffect(req, headers)
    }

    suspend fun addComment(req: AddCommentRequest): AddCommentResponse = execute { headers ->
        threadService.addComment(req, headers)
    }

    suspend fun react(req: ReactRequest): ReactResponse = execute { headers ->
        threadService.react(req, headers)
    }

    suspend fun pinDecision(req: PinDecisionRequest): PinDecisionResponse = execute { headers ->
        threadService.pinDecision(req, headers)
    }

    suspend fun starPrompt(req: StarPromptRequest): StarPromptResponse = execute { headers ->
        threadService.starPrompt(req, headers)
    }

    suspend fun getCatchUpCard(threadId: String): GetCatchUpCardResponse = execute { headers ->
        threadService.getCatchUpCard(GetCatchUpCardRequest.newBuilder().setThreadId(threadId).build(), headers)
    }

    suspend fun editCatchUpCard(req: EditCatchUpCardRequest): EditCatchUpCardResponse = execute { headers ->
        threadService.editCatchUpCard(req, headers)
    }

    suspend fun tagMembers(req: TagRequest): TagResponse = execute { headers ->
        threadService.tag(req, headers)
    }

    suspend fun getHistory(req: GetHistoryRequest): GetHistoryResponse = execute { headers ->
        threadService.getHistory(req, headers)
    }

    suspend fun signOffRelease(req: SignOffReleaseRequest): SignOffReleaseResponse = execute { headers ->
        threadService.signOffRelease(req, headers)
    }

    suspend fun listProjects(req: ListProjectsRequest = ListProjectsRequest.getDefaultInstance()): ListProjectsResponse =
        execute { headers -> projectService.listProjects(req, headers) }

    suspend fun getProject(projectId: String): GetProjectResponse = execute { headers ->
        projectService.getProject(GetProjectRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun getProjectOverview(projectId: String): GetOverviewResponse = execute { headers ->
        projectService.getOverview(GetOverviewRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun listProjectMembers(projectId: String): ProjectServiceListMembersResponse = execute { headers ->
        projectService.listMembers(ProjectServiceListMembersRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun listQueue(req: ListQueueRequest = ListQueueRequest.getDefaultInstance()): ListQueueResponse =
        execute { headers -> buildService.listQueue(req, headers) }

    suspend fun getJob(jobId: String): GetJobResponse = execute { headers ->
        buildService.getJob(GetJobRequest.newBuilder().setJobId(jobId).build(), headers)
    }

    suspend fun getJobLog(req: GetJobLogRequest): GetJobLogResponse = execute { headers ->
        buildService.getJobLog(req, headers)
    }

    suspend fun cancelJob(req: CancelJobRequest): CancelJobResponse = execute { headers ->
        buildService.cancelJob(req, headers)
    }

    suspend fun retryJob(req: RetryJobRequest): RetryJobResponse = execute { headers ->
        buildService.retryJob(req, headers)
    }

    suspend fun listLocks(): ListLocksResponse = execute { headers ->
        adminService.listLocks(ListLocksRequest.getDefaultInstance(), headers)
    }

    suspend fun saveBudget(req: SaveBudgetRequest): SaveBudgetResponse = execute { headers ->
        adminService.saveBudget(req, headers)
    }

    // ---------- WP-212 RPCs: Runs, Search, Backlog, Notifications ----------

    suspend fun getRun(runId: String): GetRunResponse = execute { headers ->
        runService.getRun(GetRunRequest.newBuilder().setRunId(runId).build(), headers)
    }

    suspend fun listRuns(req: RunServiceListRunsRequest = RunServiceListRunsRequest.getDefaultInstance()): RunServiceListRunsResponse =
        execute { headers -> runService.listRuns(req, headers) }

    suspend fun getRunSteps(runId: String): GetRunStepsResponse = execute { headers ->
        runService.getRunSteps(GetRunStepsRequest.newBuilder().setRunId(runId).build(), headers)
    }

    suspend fun listSideEffects(req: ListSideEffectsRequest): ListSideEffectsResponse = execute { headers ->
        runService.listSideEffects(req, headers)
    }

    suspend fun search(req: SearchRequest): SearchResponse = execute { headers ->
        searchService.search(req, headers)
    }

    suspend fun listCommands(): ListCommandsResponse = execute { headers ->
        searchService.listCommands(ListCommandsRequest.getDefaultInstance(), headers)
    }

    suspend fun listBacklogItems(req: ListItemsRequest): ListItemsResponse = execute { headers ->
        backlogService.listItems(req, headers)
    }

    suspend fun getBacklogItem(id: String): GetItemResponse = execute { headers ->
        backlogService.getItem(GetItemRequest.newBuilder().setId(id).build(), headers)
    }

    suspend fun createBacklogItem(req: CreateItemRequest): CreateItemResponse = execute { headers ->
        backlogService.createItem(req, headers)
    }

    suspend fun updateBacklogItem(req: UpdateItemRequest): UpdateItemResponse = execute { headers ->
        backlogService.updateItem(req, headers)
    }

    suspend fun moveBoardCard(req: MoveCardRequest): MoveCardResponse = execute { headers ->
        backlogService.moveCard(req, headers)
    }

    suspend fun resolveSyncConflict(req: ResolveSyncConflictRequest): ResolveSyncConflictResponse = execute { headers ->
        backlogService.resolveSyncConflict(req, headers)
    }

    suspend fun listNotifications(
        req: NotificationServiceListRequest = NotificationServiceListRequest.getDefaultInstance(),
    ): NotificationServiceListResponse = execute { headers ->
        notificationService.list(req, headers)
    }

    suspend fun markNotificationsRead(req: MarkReadRequest): MarkReadResponse = execute { headers ->
        notificationService.markRead(req, headers)
    }

    suspend fun markAllNotificationsRead(req: MarkAllReadRequest): MarkAllReadResponse = execute { headers ->
        notificationService.markAllRead(req, headers)
    }

    suspend fun updateNotificationPreferences(req: UpdatePreferencesRequest): UpdatePreferencesResponse =
        execute { headers -> notificationService.updatePreferences(req, headers) }

    suspend fun updateProfile(req: UpdateProfileRequest): UpdateProfileResponse = execute { headers ->
        meService.updateProfile(req, headers)
    }

    // ---------- WP-213 RPCs: Devices, Diagnostics, Team, Ledger, Briefs, Daily Log, Level-E Admin & Read-only P19/P20 ----------

    suspend fun listDevices(): ListDevicesResponse = execute { headers ->
        authService.listDevices(ListDevicesRequest.getDefaultInstance(), headers)
    }

    suspend fun revokeDevice(req: RevokeDeviceRequest): RevokeDeviceResponse = execute { headers ->
        authService.revokeDevice(req, headers)
    }

    suspend fun listMyDiagnostics(pageToken: String = ""): ListMyDiagnosticsResponse = execute { headers ->
        meService.listMyDiagnostics(ListMyDiagnosticsRequest.newBuilder().setPageToken(pageToken).build(), headers)
    }

    suspend fun deleteMyDiagnostic(req: DeleteMyDiagnosticRequest): DeleteMyDiagnosticResponse = execute { headers ->
        meService.deleteMyDiagnostic(req, headers)
    }

    suspend fun deleteAllMyDiagnostics(req: DeleteAllMyDiagnosticsRequest): DeleteAllMyDiagnosticsResponse =
        execute { headers -> meService.deleteAllMyDiagnostics(req, headers) }

    suspend fun getFairUseNotice(projectId: String = ""): GetFairUseNoticeResponse = execute { headers ->
        meService.getFairUseNotice(GetFairUseNoticeRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun getTeamToday(req: GetTodayRequest = GetTodayRequest.getDefaultInstance()): GetTodayResponse =
        execute { headers -> teamService.getToday(req, headers) }

    suspend fun getTeamDrilldown(req: GetDrilldownRequest): GetDrilldownResponse = execute { headers ->
        teamService.getDrilldown(req, headers)
    }

    suspend fun getMyLedger(req: GetMyLedgerRequest = GetMyLedgerRequest.getDefaultInstance()): GetMyLedgerResponse =
        execute { headers -> ledgerService.getMyLedger(req, headers) }

    suspend fun getTeamLedger(req: GetTeamLedgerRequest = GetTeamLedgerRequest.getDefaultInstance()): GetTeamLedgerResponse =
        execute { headers -> ledgerService.getTeamLedger(req, headers) }

    suspend fun getBrief(date: String = ""): GetBriefResponse = execute { headers ->
        briefService.getBrief(GetBriefRequest.newBuilder().setDate(date).build(), headers)
    }

    suspend fun generateBriefNow(req: GenerateNowRequest): GenerateNowResponse = execute { headers ->
        briefService.generateNow(req, headers)
    }

    suspend fun getDailyUpdate(date: String = "", projectId: String = ""): GetDailyUpdateResponse = execute { headers ->
        briefService.getDailyUpdate(
            GetDailyUpdateRequest.newBuilder().setDate(date).setProjectId(projectId).build(),
            headers,
        )
    }

    suspend fun confirmDailyUpdate(req: ConfirmDailyUpdateRequest): ConfirmDailyUpdateResponse = execute { headers ->
        briefService.confirmDailyUpdate(req, headers)
    }

    suspend fun getDailyLog(project: String, date: String = ""): GetDailyLogResponse = execute { headers ->
        dailyLogService.getDailyLog(GetDailyLogRequest.newBuilder().setProject(project).setDate(date).build(), headers)
    }

    // Level-E Emergency Admin Actions (strictly live-only, signed Reauth proof)

    suspend fun ackAlert(req: AckAlertRequest): AckAlertResponse = execute { headers ->
        adminService.ackAlert(req, headers)
    }

    suspend fun assignAlert(req: AssignAlertRequest): AssignAlertResponse = execute { headers ->
        adminService.assignAlert(req, headers)
    }

    suspend fun pauseQueue(req: PauseQueueRequest): PauseQueueResponse = execute { headers ->
        buildService.pauseQueue(req, headers)
    }

    suspend fun resumeQueue(req: ResumeQueueRequest): ResumeQueueResponse = execute { headers ->
        buildService.resumeQueue(req, headers)
    }

    suspend fun runHeavyJobsNow(req: RunHeavyJobsNowRequest): RunHeavyJobsNowResponse = execute { headers ->
        adminService.runHeavyJobsNow(req, headers)
    }

    suspend fun drainBuildNode(req: DrainBuildNodeRequest): DrainBuildNodeResponse = execute { headers ->
        adminService.drainBuildNode(req, headers)
    }

    suspend fun killSwitch(req: KillSwitchRequest): KillSwitchResponse = execute { headers ->
        adminService.killSwitch(req, headers)
    }

    suspend fun acceptOwnershipTransfer(req: AcceptOwnershipTransferRequest): AcceptOwnershipTransferResponse =
        execute { headers -> adminService.acceptOwnershipTransfer(req, headers) }

    // Read-only P18 / P19 / P20 queries

    suspend fun getHubStatus(): GetHubStatusResponse = execute { headers ->
        adminService.getHubStatus(GetHubStatusRequest.getDefaultInstance(), headers)
    }

    suspend fun listAlerts(req: ListAlertsRequest = ListAlertsRequest.getDefaultInstance()): ListAlertsResponse =
        execute { headers -> adminService.listAlerts(req, headers) }

    suspend fun listBuildNodes(): ListBuildNodesResponse = execute { headers ->
        adminService.listBuildNodes(ListBuildNodesRequest.getDefaultInstance(), headers)
    }

    suspend fun listCloudRunners(): ListCloudRunnersResponse = execute { headers ->
        adminService.listCloudRunners(ListCloudRunnersRequest.getDefaultInstance(), headers)
    }

    suspend fun listWalls(): ListWallsResponse = execute { headers ->
        adminService.listWalls(ListWallsRequest.getDefaultInstance(), headers)
    }

    suspend fun listClientErrors(req: ListClientErrorsRequest = ListClientErrorsRequest.getDefaultInstance()): ListClientErrorsResponse =
        execute { headers -> adminService.listClientErrors(req, headers) }

    suspend fun listAdminMembers(): AdminServiceListMembersResponse = execute { headers ->
        adminService.listMembers(AdminServiceListMembersRequest.getDefaultInstance(), headers)
    }

    suspend fun listRoles(): ListRolesResponse = execute { headers ->
        adminService.listRoles(ListRolesRequest.getDefaultInstance(), headers)
    }

    suspend fun getOnDutyRoster(): GetOnDutyRosterResponse = execute { headers ->
        adminService.getOnDutyRoster(GetOnDutyRosterRequest.getDefaultInstance(), headers)
    }

    suspend fun getPolicies(): GetPoliciesResponse = execute { headers ->
        adminService.getPolicies(GetPoliciesRequest.getDefaultInstance(), headers)
    }

    suspend fun listProviderAccounts(): ListProviderAccountsResponse = execute { headers ->
        adminService.listProviderAccounts(ListProviderAccountsRequest.getDefaultInstance(), headers)
    }

    suspend fun listBudgets(): ListBudgetsResponse = execute { headers ->
        adminService.listBudgets(ListBudgetsRequest.getDefaultInstance(), headers)
    }

    suspend fun getSigningOverview(): GetSigningOverviewResponse = execute { headers ->
        signingService.getSigningOverview(GetSigningOverviewRequest.getDefaultInstance(), headers)
    }

    suspend fun listCredentialExpiries(): ListCredentialExpiriesResponse = execute { headers ->
        signingService.listCredentialExpiries(ListCredentialExpiriesRequest.getDefaultInstance(), headers)
    }

    suspend fun queryAudit(req: QueryAuditRequest = QueryAuditRequest.getDefaultInstance()): QueryAuditResponse =
        execute { headers -> adminService.queryAudit(req, headers) }

    // ---------- WP-308 Phase 3 RPCs: Automations, Library, Stage Archive ----------

    suspend fun listAutomations(req: ListAutomationsRequest = ListAutomationsRequest.getDefaultInstance()): ListAutomationsResponse =
        execute { headers -> automationService.listAutomations(req, headers) }

    suspend fun getAutomation(id: String): GetAutomationResponse = execute { headers ->
        automationService.getAutomation(GetAutomationRequest.newBuilder().setId(id).build(), headers)
    }

    suspend fun pauseAutomation(req: PauseRequest): PauseResponse = execute { headers ->
        automationService.pause(req, headers)
    }

    suspend fun resumeAutomation(req: ResumeRequest): ResumeResponse = execute { headers ->
        automationService.resume(req, headers)
    }

    suspend fun listAutomationRuns(automationId: String): AutomationServiceListRunsResponse = execute { headers ->
        automationService.listRuns(
            AutomationServiceListRunsRequest.newBuilder().setAutomationId(automationId).build(),
            headers,
        )
    }

    suspend fun listAgents(projectId: String = ""): ListAgentsResponse = execute { headers ->
        libraryService.listAgents(ListAgentsRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun listSkills(projectId: String = ""): ListSkillsResponse = execute { headers ->
        libraryService.listSkills(ListSkillsRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun listPrompts(projectId: String = "", query: String = ""): ListPromptsResponse = execute { headers ->
        libraryService.listPrompts(
            ListPromptsRequest.newBuilder().setProjectId(projectId).setQuery(query).build(),
            headers,
        )
    }

    suspend fun getPromptStats(promptItemId: String): GetPromptStatsResponse = execute { headers ->
        libraryService.getPromptStats(GetPromptStatsRequest.newBuilder().setPromptItemId(promptItemId).build(), headers)
    }

    suspend fun listStages(projectId: String): ListStagesResponse = execute { headers ->
        archiveService.listStages(ListStagesRequest.newBuilder().setProjectId(projectId).build(), headers)
    }

    suspend fun getStageSnapshot(snapshotId: String): ArchiveServiceGetSnapshotResponse = execute { headers ->
        archiveService.getSnapshot(ArchiveServiceGetSnapshotRequest.newBuilder().setSnapshotId(snapshotId).build(), headers)
    }

    suspend fun exportStageToFeishuDoc(req: ExportToFeishuDocRequest): ExportToFeishuDocResponse = execute { headers ->
        archiveService.exportToFeishuDoc(req, headers)
    }

    companion object {
        fun normalizeRpcUrl(hubBaseUrl: String): String {
            val trimmed = hubBaseUrl.trim().trimEnd('/')
            return if (trimmed.endsWith("/rpc")) trimmed else "$trimmed/rpc"
        }
    }
}
