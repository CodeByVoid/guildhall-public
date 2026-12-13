package com.guildhall.android

import android.os.Build
import com.google.protobuf.ByteString
import com.guildhall.android.feature.admin.EmergencyAdminGateway
import com.guildhall.android.feature.admin.RpcEmergencyAdminGateway
import com.guildhall.android.feature.newthread.CreatedThreadResult
import com.guildhall.android.feature.newthread.NewThreadGateway
import com.guildhall.android.feature.newthread.RpcNewThreadGateway
import com.guildhall.android.feature.projects.ProjectOverviewGateway
import com.guildhall.android.feature.settings.GuildThemePreference
import com.guildhall.android.feature.thread.RpcThreadActionGateway
import com.guildhall.android.feature.thread.ThreadActionGateway
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildTab
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.android.ui.SignInErrorKind
import com.guildhall.android.ui.SignInUiState
import com.guildhall.core.data.diagnostics.CrashReporter
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.reducers.BuildqReducer
import com.guildhall.core.data.reducers.HubReducer
import com.guildhall.core.data.reducers.JobReducer
import com.guildhall.core.data.reducers.MeReducer
import com.guildhall.core.data.reducers.ProjectReducer
import com.guildhall.core.data.reducers.ProtoMappers
import com.guildhall.core.data.reducers.ThreadReducer
import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.PrivacyGateStore
import com.guildhall.core.data.stores.PrivacyNoticeGateway
import com.guildhall.core.data.stores.SetupReadOnlyStore
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.model.BuildqState
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildULID
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.HubState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.JobState
import com.guildhall.core.model.MeState
import com.guildhall.core.model.PrivacyRecord
import com.guildhall.core.model.ProjectState
import com.guildhall.core.model.StreamTopic
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.core.model.ThreadState
import com.guildhall.core.net.AuthTokens
import com.guildhall.core.net.CustomTabsAuthLauncher
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.net.GuildRpcClient
import com.guildhall.core.net.PkcePair
import com.guildhall.core.net.SingleFlightTokenManager
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.AckPrivacyNoticeResponse
import com.guildhall.v1.CancelJobRequest
import com.guildhall.v1.ClientKind
import com.guildhall.v1.CompleteLoginRequest
import com.guildhall.v1.DeviceInfo
import com.guildhall.v1.GetOverviewResponse
import com.guildhall.v1.GetPrivacyNoticeResponse
import com.guildhall.v1.Lock
import com.guildhall.v1.RedirectKind
import com.guildhall.v1.ServerFrame
import com.guildhall.v1.StartFeishuLoginRequest
import java.util.Base64
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/**
 * Coordinates P01 Feishu OAuth PKCE sign-in, V6 Privacy Notice Gate, V6 Global HubStatusIndicator,
 * P28 read-only setup, V6 crash capture switches, adaptive tabs, and P21 deep-link navigation.
 */
class AppController(
    private val rpcClientFactory: (hubBaseUrl: String, tokenManager: SingleFlightTokenManager) -> GuildRpcClient,
    private val sessionPersistence: com.guildhall.core.net.SessionPersistence,
    private val crashReporter: CrashReporter,
    private val clock: GuildClock = SystemGuildClock,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate),
    private val reauthPublicKeyProvider: () -> ByteArray? = { null },
    private val onLaunchCustomTab: (authorizeUrl: String) -> Unit = {},
    private val onSignedInSessionReady: (hubBaseUrl: String, tokenManager: SingleFlightTokenManager) -> Unit = { _, _ -> },
    private val onSignedOutSessionClosed: () -> Unit = {},
    initialLocale: GuildLocale = GuildLocale.systemDefault(),
) {
    private val hubStatusStore = HubStatusStore(clock)

    private var tokenManager: SingleFlightTokenManager? = null
    private var rpcClient: GuildRpcClient? = null
    private var privacyGateStore: PrivacyGateStore? = null
    private var setupReadOnlyStore: SetupReadOnlyStore? = null
    private var pendingPkce: PkcePair? = null
    private var pendingOAuthState: String? = null
    private var queuedDeepLink: GuildDeepLinkRoute? = null

    private var hubState: HubState = HubReducer.initial()
    private var meState: MeState = MeReducer.initial()
    private var buildqState: BuildqState = BuildqReducer.initial()
    private val projectStates: MutableMap<String, ProjectState> = LinkedHashMap()
    private val threadStates: MutableMap<String, ThreadState> = LinkedHashMap()
    private val jobStates: MutableMap<String, JobState> = LinkedHashMap()

    private val _uiModel = MutableStateFlow(
        ShellUiModel(
            locale = initialLocale,
            crashPolicy = crashReporter.policy.value,
            nowMs = clock.nowMs(),
        ),
    )
    val uiModel: StateFlow<ShellUiModel> = _uiModel.asStateFlow()

    init {
        scope.launch {
            hubStatusStore.snapshot.collect { snap ->
                _uiModel.update { it.copy(hubStatus = snap, nowMs = clock.nowMs()) }
            }
        }
        scope.launch {
            crashReporter.policy.collect { policy ->
                _uiModel.update { it.copy(crashPolicy = policy) }
            }
        }
    }

    fun updateHubAddress(address: String) {
        _uiModel.update {
            it.copy(signInState = it.signInState.copy(hubAddress = address, errorKind = null, errorDetail = null))
        }
    }

    fun setLocale(locale: GuildLocale) {
        _uiModel.update { it.copy(locale = locale) }
    }

    fun setThemePreference(preference: GuildThemePreference) {
        _uiModel.update { it.copy(themePreference = preference) }
    }

    fun emergencyAdminGateway(): EmergencyAdminGateway? = rpcClient?.let(::RpcEmergencyAdminGateway)

    fun selectTab(tab: GuildTab) {
        val route = when (tab) {
            GuildTab.INBOX -> GuildDeepLinkRoute.Inbox
            else -> GuildDeepLinkRoute.Home
        }
        _uiModel.update { it.copy(activeTab = tab, activeRoute = route, showSetupReadOnly = false) }
    }

    fun navigateRoute(route: GuildDeepLinkRoute) {
        val targetTab = when (route) {
            GuildDeepLinkRoute.Inbox, is GuildDeepLinkRoute.Alert, GuildDeepLinkRoute.Notifications -> GuildTab.INBOX
            is GuildDeepLinkRoute.Project, is GuildDeepLinkRoute.ProjectBoard, is GuildDeepLinkRoute.BacklogItem, is GuildDeepLinkRoute.StageArchive -> GuildTab.PROJECTS
            is GuildDeepLinkRoute.Run, GuildDeepLinkRoute.RunsHistory, is GuildDeepLinkRoute.Job -> GuildTab.RUNS
            GuildDeepLinkRoute.Settings,
            GuildDeepLinkRoute.SettingsPrivacy,
            GuildDeepLinkRoute.SettingsSigning,
            GuildDeepLinkRoute.Privacy,
            is GuildDeepLinkRoute.AdminHub,
            is GuildDeepLinkRoute.AdminPeople,
            GuildDeepLinkRoute.AdminAudit,
            GuildDeepLinkRoute.TeamDashboard,
            is GuildDeepLinkRoute.TeamDrilldown,
            is GuildDeepLinkRoute.Brief,
            GuildDeepLinkRoute.UsageLedger,
            is GuildDeepLinkRoute.DailyLog,
            is GuildDeepLinkRoute.Automations,
            is GuildDeepLinkRoute.AutomationBuilder,
            is GuildDeepLinkRoute.Library,
            is GuildDeepLinkRoute.Search -> GuildTab.ME
            else -> _uiModel.value.activeTab
        }
        _uiModel.update {
            it.copy(
                activeTab = targetTab,
                activeRoute = route,
                showSetupReadOnly = route == GuildDeepLinkRoute.Setup,
            )
        }
    }

    fun openSetupReadOnly() {
        _uiModel.update { it.copy(showSetupReadOnly = true) }
        refreshSetupProgress()
    }

    fun closeSetupReadOnly() {
        _uiModel.update {
            it.copy(
                showSetupReadOnly = false,
                activeRoute = if (it.activeRoute == GuildDeepLinkRoute.Setup) GuildDeepLinkRoute.Home else it.activeRoute,
            )
        }
    }

    fun refreshSetupProgress() {
        val store = setupReadOnlyStore ?: return
        scope.launch {
            store.refresh()
            _uiModel.update { it.copy(setupState = store.state.value) }
        }
    }

    fun startFeishuSignIn() {
        val hubUrl = _uiModel.value.signInState.hubAddress.trim()
        if (hubUrl.isEmpty()) return
        val tm = SingleFlightTokenManager(
            hubBaseUrl = hubUrl,
            persistence = sessionPersistence,
            clock = clock,
            onDeviceRevoked = { handleDeviceRevoked() },
        )
        val client = rpcClientFactory(hubUrl, tm)
        attachSessionClients(tm, client)

        val pkce = PkcePair.generate()
        pendingPkce = pkce
        _uiModel.update {
            it.copy(signInState = it.signInState.copy(isConnecting = true, errorKind = null, errorDetail = null))
        }

        scope.launch {
            try {
                val deviceId = tm.deviceId()
                val req = StartFeishuLoginRequest.newBuilder()
                    .setPlatform(ClientKind.CLIENT_KIND_ANDROID)
                    .setRedirectKind(RedirectKind.REDIRECT_KIND_APP_SCHEME)
                    .setDeviceId(deviceId)
                    .build()
                val resp = client.startFeishuLogin(req)
                pendingOAuthState = resp.state
                val launchUrl = CustomTabsAuthLauncher.buildAuthorizeUrl(resp.authorizeUrl, pkce)
                onLaunchCustomTab(launchUrl)
            } catch (err: GuildError) {
                applySignInError(err)
            } catch (t: Throwable) {
                _uiModel.update {
                    it.copy(
                        signInState = it.signInState.copy(
                            isConnecting = false,
                            errorKind = SignInErrorKind.CUSTOM,
                            errorDetail = t.message ?: "Unable to connect to hub",
                        ),
                    )
                }
            }
        }
    }

    /**
     * Parses any incoming `guildhall://` deep link URL (from Activity intent or push tap).
     * `guildhall://auth?code=...&state=...` completes Custom Tabs OAuth PKCE; all other targets
     * navigate immediately once signed in and past the V6 privacy notice gate, or queue until then.
     */
    fun handleDeepLink(url: String?) {
        val route = DeepLinkRouter.parse(url) ?: return
        when (route) {
            is GuildDeepLinkRoute.AuthCallback -> completeFeishuOAuth(route.code, route.state)
            GuildDeepLinkRoute.Setup -> openSetupReadOnly()
            else -> {
                val cur = _uiModel.value
                if (cur.authPhase == AuthFlowPhase.SIGNED_IN && cur.privacyGateState is PrivacyGateState.Acked) {
                    navigateRoute(route)
                } else {
                    queuedDeepLink = route
                }
            }
        }
    }

    private fun completeFeishuOAuth(code: String, state: String?) {
        val client = rpcClient ?: return
        val tm = tokenManager ?: return
        val pkce = pendingPkce
        if (pendingOAuthState != null && state != null && state != pendingOAuthState) {
            _uiModel.update {
                it.copy(
                    signInState = it.signInState.copy(
                        isConnecting = false,
                        errorKind = SignInErrorKind.CUSTOM,
                        errorDetail = "OAuth state mismatch",
                    ),
                )
            }
            return
        }

        scope.launch {
            try {
                val deviceId = tm.deviceId()
                val deviceName = "${Build.MANUFACTURER ?: "Android"} ${Build.MODEL ?: "Device"}".trim()
                val deviceInfoBuilder = DeviceInfo.newBuilder()
                    .setDeviceId(deviceId)
                    .setClientKind(ClientKind.CLIENT_KIND_ANDROID)
                    .setAppVersion(BuildConfig.VERSION_NAME)
                    .setBuildNumber(BuildConfig.VERSION_CODE.toString())
                    .setOsVersion("Android ${Build.VERSION.RELEASE ?: "unknown"} (API ${Build.VERSION.SDK_INT})")
                    .setDeviceName(deviceName)
                    .setLanguage(_uiModel.value.locale.tag)
                reauthPublicKeyProvider()?.takeIf { it.isNotEmpty() }?.let { pubDer ->
                    deviceInfoBuilder.setReauthPublicKey(ByteString.copyFrom(pubDer))
                }
                val deviceInfo = deviceInfoBuilder.build()
                val req = CompleteLoginRequest.newBuilder()
                    .setOneTimeCode(code)
                    .setDeviceInfo(deviceInfo)
                    .setCodeVerifier(pkce?.verifier.orEmpty())
                    .build()
                val resp = client.completeLogin(req)
                val memberId = resp.memberId
                tm.updateTokens(
                    AuthTokens(
                        hubBaseUrl = client.hubBaseUrl,
                        accessToken = resp.accessToken,
                        refreshToken = resp.refreshToken,
                        deviceId = resp.deviceId.ifEmpty { deviceId },
                        memberId = memberId,
                        accessExpiresAtMs = resp.accessExpiresAt,
                        issuedAtMs = clock.nowMs(),
                    ),
                )
                pendingPkce = null
                pendingOAuthState = null

                _uiModel.update {
                    it.copy(
                        authPhase = AuthFlowPhase.SIGNED_IN,
                        signInState = it.signInState.copy(isConnecting = false, errorKind = null),
                    )
                }

                // Evaluate V6 Privacy Notice Gate BEFORE allowing Home!
                val privacyRecord = if (resp.hasPrivacy()) {
                    PrivacyRecord(
                        currentVersion = resp.privacy.currentVersion,
                        ackedVersion = resp.privacy.ackedVersion,
                        needsAck = resp.privacy.ackedVersion < resp.privacy.currentVersion,
                    )
                } else {
                    null
                }
                val gate = privacyGateStore
                if (gate != null) {
                    if (privacyRecord != null) {
                        gate.evaluatePrivacyState(privacyRecord)
                    } else {
                        gate.refreshFromServer(lastKnownAckedVersion = 0)
                    }
                    syncPrivacyGateState(gate.state.value)
                }

                onSignedInSessionReady(client.hubBaseUrl, tm)
                refreshWorkspaceData()
            } catch (err: GuildError) {
                applySignInError(err)
            } catch (t: Throwable) {
                _uiModel.update {
                    it.copy(
                        signInState = it.signInState.copy(
                            isConnecting = false,
                            errorKind = SignInErrorKind.CUSTOM,
                            errorDetail = t.message ?: "Sign-in failed",
                        ),
                    )
                }
            }
        }
    }

    fun acknowledgePrivacyNotice() {
        val gate = privacyGateStore ?: return
        val tm = tokenManager
        scope.launch {
            val deviceId = tm?.deviceId() ?: GuildULID.generate("dev_", clock.nowMs())
            gate.acknowledge(deviceId)
            syncPrivacyGateState(gate.state.value)
        }
    }

    fun retryPrivacyNotice() {
        val gate = privacyGateStore ?: return
        scope.launch {
            gate.refreshFromServer()
            syncPrivacyGateState(gate.state.value)
        }
    }

    fun onPrivacyNoticeVersionPublished(newVersion: Int) {
        val gate = privacyGateStore ?: return
        scope.launch {
            gate.onNoticeVersionPublished(newVersion)
            syncPrivacyGateState(gate.state.value)
        }
    }

    fun applyHubStatus(status: HubStatusState?) {
        hubStatusStore.applyHubStatus(status, clock.nowMs())
    }

    fun updateConnectionState(state: StreamConnectionState) {
        hubStatusStore.updateConnectionState(state, clock.nowMs())
        _uiModel.update { it.copy(isHubOnline = state is StreamConnectionState.Connected) }
    }

    fun setPendingOutboxCount(count: Int) {
        _uiModel.update { it.copy(pendingOutboxCount = count.coerceAtLeast(0)) }
    }

    fun threadActionGateway(): ThreadActionGateway? = rpcClient?.let(::RpcThreadActionGateway)

    fun newThreadGateway(): NewThreadGateway? = rpcClient?.let(::RpcNewThreadGateway)

    fun projectOverviewGateway(): ProjectOverviewGateway? = rpcClient?.let { client ->
        object : ProjectOverviewGateway {
            override suspend fun getOverview(projectId: String): GetOverviewResponse =
                client.getProjectOverview(projectId)

            override suspend fun listLocks(): List<Lock> = client.listLocks().locksList
        }
    }

    fun onThreadCreated(result: CreatedThreadResult) {
        val thread = result.thread
        val initialMessages = listOfNotNull(result.firstMessage)
        val initialState = ThreadState(
            topic = StreamTopic.thread(thread.id),
            lastSeq = thread.lastSeq,
            hasSnapshot = true,
            thread = thread,
            messages = initialMessages,
            queued = initialMessages.filter { it.state == com.guildhall.v1.MessageState.MESSAGE_STATE_QUEUED.name },
        )
        threadStates[thread.id] = initialState
        _uiModel.update { cur ->
            val mergedThreads = (listOf(thread) + cur.threads).distinctBy { it.id }
            cur.copy(
                threads = mergedThreads,
                threadStates = threadStates.toMap(),
            )
        }
        navigateRoute(GuildDeepLinkRoute.Thread(thread.id))
    }

    fun cancelJob(jobId: String) {
        val client = rpcClient ?: return
        scope.launch {
            runCatching {
                client.cancelJob(
                    CancelJobRequest.newBuilder()
                        .setIdempotencyKey(GuildUUIDv7.generate(clock.nowMs()))
                        .setJobId(jobId)
                        .build(),
                )
            }
        }
    }

    fun applyStreamFrame(frame: ServerFrame) {
        val nowMs = clock.nowMs()
        if (frame.frameCase == ServerFrame.FrameCase.HUB_STATUS) {
            hubState = HubReducer.reduce(hubState, frame)
            hubStatusStore.applyHubState(hubState, nowMs)
            return
        }
        val topic = when (frame.frameCase) {
            ServerFrame.FrameCase.SNAPSHOT -> frame.snapshot.topic
            ServerFrame.FrameCase.EVENT -> frame.event.topic
            ServerFrame.FrameCase.BATCH -> frame.batch.eventsList.firstOrNull()?.topic.orEmpty()
            ServerFrame.FrameCase.RESYNC -> frame.resync.topic
            ServerFrame.FrameCase.PRESENCE_UPDATE -> StreamTopic.thread(frame.presenceUpdate.threadId)
            ServerFrame.FrameCase.TYPING_UPDATE -> StreamTopic.thread(frame.typingUpdate.threadId)
            else -> ""
        }
        when {
            topic == StreamTopic.HUB -> {
                hubState = HubReducer.reduce(hubState, frame)
                hubStatusStore.applyHubState(hubState, nowMs)
            }
            topic == StreamTopic.ME -> {
                meState = MeReducer.reduce(meState, frame)
                meState.privacy?.let { p ->
                    if (p.needsAck && p.currentVersion > p.ackedVersion) {
                        onPrivacyNoticeVersionPublished(p.currentVersion)
                    }
                }
                _uiModel.update { cur ->
                    cur.copy(
                        meState = meState,
                        jobs = (buildqState.jobs + meState.myJobs).distinctBy { it.id },
                        nowMs = nowMs,
                    )
                }
            }
            topic == StreamTopic.BUILDQ -> {
                buildqState = BuildqReducer.reduce(buildqState, frame)
                _uiModel.update { cur ->
                    cur.copy(
                        buildqState = buildqState,
                        jobs = (buildqState.jobs + meState.myJobs).distinctBy { it.id },
                        nowMs = nowMs,
                    )
                }
            }
            topic.startsWith("project:") -> {
                val prev = projectStates[topic] ?: ProjectReducer.initial(topic)
                val next = ProjectReducer.reduce(prev, frame)
                projectStates[topic] = next
                val allProjectThreads = projectStates.values.flatMap { it.threads }
                val allProjects = projectStates.values.mapNotNull { it.project }
                _uiModel.update { cur ->
                    cur.copy(
                        projects = (allProjects + cur.projects).distinctBy { it.id },
                        threads = (allProjectThreads + cur.threads).distinctBy { it.id },
                        nowMs = nowMs,
                    )
                }
            }
            topic.startsWith("thread:") -> {
                val tid = topic.removePrefix("thread:")
                val prev = threadStates[tid] ?: ThreadReducer.initial(topic)
                val next = ThreadReducer.reduce(prev, frame)
                threadStates[tid] = next
                _uiModel.update { cur ->
                    val updatedThreads = next.thread?.let { t ->
                        (listOf(t) + cur.threads).distinctBy { it.id }
                    } ?: cur.threads
                    cur.copy(
                        threads = updatedThreads,
                        threadStates = threadStates.toMap(),
                        nowMs = nowMs,
                    )
                }
            }
            topic.startsWith("job:") -> {
                val jid = topic.removePrefix("job:")
                val prev = jobStates[jid] ?: JobReducer.initial(topic)
                val next = JobReducer.reduce(prev, frame)
                jobStates[jid] = next
                val logText = if (next.logTailBase64.isNotBlank()) {
                    runCatching {
                        String(Base64.getDecoder().decode(next.logTailBase64), Charsets.UTF_8)
                    }.getOrDefault("")
                } else {
                    ""
                }
                _uiModel.update { cur ->
                    val nextLogs = if (logText.isNotEmpty()) cur.jobLogTails + (jid to logText) else cur.jobLogTails
                    cur.copy(jobLogTails = nextLogs, nowMs = nowMs)
                }
            }
        }
    }

    fun refreshWorkspaceData() {
        val client = rpcClient ?: return
        scope.launch {
            val projectsResp = runCatching { client.listProjects() }.getOrNull()
            val threadsResp = runCatching { client.listThreads() }.getOrNull()
            val queueResp = runCatching { client.listQueue() }.getOrNull()
            val meResp = runCatching { client.getMe() }.getOrNull()

            val mappedProjects = projectsResp?.projectsList?.mapNotNull(ProtoMappers::project).orEmpty()
            val mappedThreads = threadsResp?.threadsList?.mapNotNull(ProtoMappers::thread).orEmpty()
            val mappedJobs = queueResp?.jobsList?.map(ProtoMappers::buildJob).orEmpty()
            val mappedQueueStatus = queueResp?.takeIf { it.hasStatus() }?.status?.let(ProtoMappers::queueStatus)
            val mappedMember = meResp?.takeIf { it.hasMember() }?.member?.let(ProtoMappers::member)

            if (mappedMember != null) {
                meState = meState.copy(member = mappedMember)
            }
            if (mappedJobs.isNotEmpty() || mappedQueueStatus != null) {
                buildqState = buildqState.copy(jobs = mappedJobs, status = mappedQueueStatus ?: buildqState.status)
            }
            _uiModel.update { cur ->
                cur.copy(
                    meState = meState,
                    buildqState = buildqState,
                    projects = if (mappedProjects.isNotEmpty()) mappedProjects else cur.projects,
                    threads = if (mappedThreads.isNotEmpty()) mappedThreads else cur.threads,
                    jobs = if (mappedJobs.isNotEmpty()) mappedJobs else cur.jobs,
                    nowMs = clock.nowMs(),
                )
            }
        }
    }

    fun toggleMemberCrashReporting(enabled: Boolean) {
        val current = crashReporter.policy.value
        val updated = current.copy(memberEnabled = enabled)
        crashReporter.updatePolicy(updated)
        val client = rpcClient ?: return
        scope.launch {
            runCatching { client.setMyCrashReporting(enabled) }
        }
    }

    fun signOut() {
        val client = rpcClient
        val tm = tokenManager
        scope.launch {
            if (client != null) {
                runCatching { client.logout() }
            }
            tm?.clearSession()
            onSignedOutSessionClosed()
            _uiModel.update {
                it.copy(
                    authPhase = AuthFlowPhase.SIGNED_OUT,
                    privacyGateState = PrivacyGateState.Unknown,
                    activeTab = GuildTab.HOME,
                    activeRoute = GuildDeepLinkRoute.Home,
                    showSetupReadOnly = false,
                )
            }
        }
    }

    private suspend fun handleDeviceRevoked() {
        onSignedOutSessionClosed()
        _uiModel.update {
            it.copy(
                authPhase = AuthFlowPhase.SIGNED_OUT,
                privacyGateState = PrivacyGateState.Unknown,
                signInState = it.signInState.copy(
                    isConnecting = false,
                    errorKind = SignInErrorKind.SESSION_EXPIRED,
                ),
            )
        }
    }

    private fun attachSessionClients(tm: SingleFlightTokenManager, client: GuildRpcClient) {
        tokenManager = tm
        rpcClient = client
        val clientTag = "android ${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE})"
        val gate = PrivacyGateStore(
            gateway = object : PrivacyNoticeGateway {
                override suspend fun getPrivacyNotice(version: Int?): GetPrivacyNoticeResponse =
                    client.getPrivacyNotice(version)

                override suspend fun ackPrivacyNotice(
                    version: Int,
                    client: String,
                    deviceId: String,
                ): AckPrivacyNoticeResponse = this@AppController.rpcClient!!.ackPrivacyNotice(
                    version = version,
                    client = client,
                    deviceId = deviceId,
                )
            },
            clientTag = clientTag,
        )
        privacyGateStore = gate
        scope.launch {
            gate.state.collect { st -> syncPrivacyGateState(st) }
        }
        setupReadOnlyStore = SetupReadOnlyStore { client.getSetupState() }
    }

    private fun syncPrivacyGateState(state: PrivacyGateState) {
        val acked = state is PrivacyGateState.Acked
        crashReporter.updatePolicy(crashReporter.policy.value.copy(noticeAcked = acked))
        _uiModel.update { it.copy(privacyGateState = state) }
        if (acked) {
            val pending = queuedDeepLink
            if (pending != null) {
                queuedDeepLink = null
                navigateRoute(pending)
            }
            scope.launch(Dispatchers.IO) {
                crashReporter.flushPending()
            }
        }
    }

    private fun applySignInError(err: GuildError) {
        val kind = when (err.reason) {
            ErrorReason.NotProvisioned -> SignInErrorKind.NOT_PROVISIONED
            ErrorReason.MemberDeactivated -> SignInErrorKind.DEACTIVATED
            ErrorReason.DeviceRevoked, ErrorReason.TokenExpired -> SignInErrorKind.SESSION_EXPIRED
            else -> SignInErrorKind.CUSTOM
        }
        _uiModel.update {
            it.copy(
                signInState = it.signInState.copy(
                    isConnecting = false,
                    errorKind = kind,
                    errorDetail = err.detailMessage,
                ),
            )
        }
    }
}
