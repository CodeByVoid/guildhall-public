package com.guildhall.core.data.stores

import com.guildhall.core.data.reducers.HubReducer
import com.guildhall.core.model.*
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.*
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

// ---------- V6 Privacy Notice Gate Store (Dev Plan §7.16, Master Plan C27 CR13, WP-185) ----------

data class PrivacyNoticeContent(
    val version: Int,
    val textEn: String,
    val textZh: String,
    val publishedAtMs: Long,
    val contactAdminName: String,
)

sealed interface PrivacyGateState {
    data object Unknown : PrivacyGateState
    data object Loading : PrivacyGateState
    data class NeedsAck(
        val notice: PrivacyNoticeContent,
        val currentVersion: Int,
        val ackedVersion: Int,
        val isSubmitting: Boolean = false,
        val submitError: String? = null,
    ) : PrivacyGateState
    data class Acked(
        val version: Int,
        val ackedAtMs: Long? = null,
    ) : PrivacyGateState
    data class Error(
        val message: String,
        val currentVersion: Int = 0,
        val ackedVersion: Int = 0,
    ) : PrivacyGateState
}

interface PrivacyNoticeGateway {
    suspend fun getPrivacyNotice(version: Int? = null): GetPrivacyNoticeResponse
    suspend fun ackPrivacyNotice(version: Int, client: String, deviceId: String): AckPrivacyNoticeResponse
}

/**
 * Manages the mandatory full-screen V6 privacy notice gate:
 * - Blocks Home on first sign-in AND whenever `GetPrivacyNotice` or `Welcome.privacy` or
 *   `privacy.notice_published` reports `ackedVersion < currentVersion`.
 * - Single acknowledgement action (`acknowledge`); NO decline path (Q17 / R38).
 */
class PrivacyGateStore(
    private val gateway: PrivacyNoticeGateway,
    private val clientTag: String = "android 0.1.0 (1)",
) {
    private val _state = MutableStateFlow<PrivacyGateState>(PrivacyGateState.Unknown)
    val state: StateFlow<PrivacyGateState> = _state.asStateFlow()

    val isBlockingHome: Boolean
        get() = when (_state.value) {
            is PrivacyGateState.Acked -> false
            else -> true
        }

    /**
     * Evaluates `PrivacyState` from `CompleteLogin`, `GetMe`, or `Welcome`, loading the full
     * bilingual notice whenever `ackedVersion < currentVersion`.
     */
    suspend fun evaluatePrivacyState(privacy: PrivacyRecord?) {
        if (privacy == null || privacy.currentVersion <= 0) {
            // Only possible before P28 step 12 publishes version 1 (Dev Plan §7.16).
            _state.value = PrivacyGateState.Acked(version = 0)
            return
        }
        if (privacy.ackedVersion >= privacy.currentVersion && !privacy.needsAck) {
            _state.value = PrivacyGateState.Acked(version = privacy.ackedVersion)
            return
        }
        loadNoticeAndGate(expectedCurrent = privacy.currentVersion, ackedVersion = privacy.ackedVersion)
    }

    /**
     * Calls `MeService.GetPrivacyNotice` directly (at sign-in, app start, foreground return, or
     * upon `privacy.notice_published`) and blocks Home whenever the published version is newer
     * than the member's last acked version.
     */
    suspend fun refreshFromServer(lastKnownAckedVersion: Int = currentAckedVersion()) {
        val current = _state.value
        val prevAcked = when (current) {
            is PrivacyGateState.Acked -> maxOf(current.version, lastKnownAckedVersion)
            is PrivacyGateState.NeedsAck -> maxOf(current.ackedVersion, lastKnownAckedVersion)
            is PrivacyGateState.Error -> maxOf(current.ackedVersion, lastKnownAckedVersion)
            else -> lastKnownAckedVersion
        }
        _state.value = PrivacyGateState.Loading
        try {
            val resp = gateway.getPrivacyNotice()
            if (!resp.hasNotice() || resp.notice.version <= 0) {
                _state.value = PrivacyGateState.Acked(version = prevAcked)
                return
            }
            val n = resp.notice
            val serverAckedThisVersion = resp.hasAckedAt() && resp.ackedAt > 0L
            if (serverAckedThisVersion || prevAcked >= n.version) {
                _state.value = PrivacyGateState.Acked(
                    version = maxOf(prevAcked, n.version),
                    ackedAtMs = if (resp.hasAckedAt()) resp.ackedAt else null,
                )
            } else {
                _state.value = PrivacyGateState.NeedsAck(
                    notice = PrivacyNoticeContent(
                        version = n.version,
                        textEn = n.textEn,
                        textZh = n.textZh,
                        publishedAtMs = n.publishedAt,
                        contactAdminName = resp.contactAdminName.ifEmpty { "Admin" },
                    ),
                    currentVersion = n.version,
                    ackedVersion = prevAcked,
                )
            }
        } catch (t: Throwable) {
            _state.value = PrivacyGateState.Error(
                message = t.message ?: "Failed to load privacy notice",
                ackedVersion = prevAcked,
            )
        }
    }

    /**
     * Triggered when `privacy.notice_published {version}` arrives on the `me` topic.
     */
    suspend fun onNoticeVersionPublished(newVersion: Int) {
        val acked = currentAckedVersion()
        if (newVersion > acked) {
            loadNoticeAndGate(expectedCurrent = newVersion, ackedVersion = acked)
        }
    }

    /**
     * Calls `MeService.AckPrivacyNotice{version, client, deviceId}` and unlocks Home only on success.
     */
    suspend fun acknowledge(deviceId: String): Boolean {
        val current = _state.value as? PrivacyGateState.NeedsAck ?: return false
        _state.value = current.copy(isSubmitting = true, submitError = null)
        return try {
            val resp = gateway.ackPrivacyNotice(
                version = current.notice.version,
                client = clientTag,
                deviceId = deviceId,
            )
            val ackedVer = if (resp.hasPrivacy()) resp.privacy.ackedVersion else resp.version.takeIf { it > 0 } ?: current.notice.version
            _state.value = PrivacyGateState.Acked(
                version = ackedVer,
                ackedAtMs = if (resp.ackedAt > 0L) resp.ackedAt else null,
            )
            true
        } catch (t: Throwable) {
            _state.value = current.copy(
                isSubmitting = false,
                submitError = t.message ?: "Not saved",
            )
            false
        }
    }

    private suspend fun loadNoticeAndGate(expectedCurrent: Int, ackedVersion: Int) {
        _state.value = PrivacyGateState.Loading
        try {
            val resp = gateway.getPrivacyNotice()
            if (!resp.hasNotice()) {
                _state.value = PrivacyGateState.Error("Empty privacy notice", expectedCurrent, ackedVersion)
                return
            }
            val n = resp.notice
            _state.value = PrivacyGateState.NeedsAck(
                notice = PrivacyNoticeContent(
                    version = n.version,
                    textEn = n.textEn,
                    textZh = n.textZh,
                    publishedAtMs = n.publishedAt,
                    contactAdminName = resp.contactAdminName.ifEmpty { "Admin" },
                ),
                currentVersion = maxOf(expectedCurrent, n.version),
                ackedVersion = ackedVersion,
            )
        } catch (t: Throwable) {
            _state.value = PrivacyGateState.Error(
                message = t.message ?: "Failed to load privacy notice",
                currentVersion = expectedCurrent,
                ackedVersion = ackedVersion,
            )
        }
    }

    private fun currentAckedVersion(): Int = when (val s = _state.value) {
        is PrivacyGateState.Acked -> s.version
        is PrivacyGateState.NeedsAck -> s.ackedVersion
        is PrivacyGateState.Error -> s.ackedVersion
        else -> 0
    }
}

// ---------- V6 Global Header HubStatusStore (Dev Plan §2.7, §7.13, Master Plan C27 CR11) ----------

data class HubStatusUiSnapshot(
    val status: HubStatusState? = null,
    val connectionState: StreamConnectionState = StreamConnectionState.Disconnected,
    val indicator: HeaderIndicatorState = HeaderIndicatorState(),
    val activeReasons: List<DegradedReasonState> = emptyList(),
    val isHubReachable: Boolean = false,
    val retryInSeconds: Int? = null,
)

/**
 * Global header hub status store combining `HubStatus` stream frames with `StreamConnectionState`:
 * - Hidden while the hub is healthy (`indicator.visible == false`).
 * - Synthesizes `DEGRADED_KIND_HUB_UNREACHABLE` once disconnected for > 10 s (Dev Plan §7.13).
 * - Orders reasons by normative priority (`hub_unreachable`, `on_battery`, `memory_pressure`,
 *   `disk_low`, `queue_paused`, `window_active`).
 * - Computes local `{countdown}` from `nextStartAt`/`nextEndAt` with zero hardcoded window times.
 */
class HubStatusStore(
    private val clock: GuildClock = SystemGuildClock,
) {
    private var latestHubStatus: HubStatusState? = null
    private var latestConnection: StreamConnectionState = StreamConnectionState.Disconnected

    private val _snapshot = MutableStateFlow(HubStatusUiSnapshot())
    val snapshot: StateFlow<HubStatusUiSnapshot> = _snapshot.asStateFlow()

    fun applyHubStatus(status: HubStatusState?, nowMs: Long = clock.nowMs()) {
        latestHubStatus = status
        recompute(nowMs)
    }

    fun applyHubState(hubState: HubState, nowMs: Long = clock.nowMs()) {
        latestHubStatus = hubState.status
        recompute(nowMs)
    }

    fun updateConnectionState(state: StreamConnectionState, nowMs: Long = clock.nowMs()) {
        latestConnection = state
        recompute(nowMs)
    }

    fun tick(nowMs: Long = clock.nowMs()) {
        recompute(nowMs)
    }

    fun windowCountdownSeconds(nowMs: Long = clock.nowMs()): Long? {
        val win = latestHubStatus?.window ?: return null
        val target = if (win.active) win.nextEndAt else win.nextStartAt
        if (target == null) return null
        return ((target - nowMs) / 1_000L).coerceAtLeast(0L)
    }

    /**
     * Dev Plan §2.7: show window banner 30 minutes before start or during window,
     * ONLY when `affects_me` contains `DEGRADED_KIND_WINDOW_ACTIVE`.
     */
    fun shouldShowWindowBanner(nowMs: Long = clock.nowMs()): Boolean {
        val st = latestHubStatus ?: return false
        val win = st.window ?: return false
        if (!win.enabled || !win.effective) return false
        if (!st.affectsMe.contains(DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name)) return false
        if (win.active) return true
        val nextStart = win.nextStartAt ?: return false
        val remaining = nextStart - nowMs
        return remaining in 0L..PRE_WINDOW_BANNER_LEAD_MS
    }

    private fun recompute(nowMs: Long) {
        val baseStatus = latestHubStatus
        val conn = latestConnection
        val unreachableKind = DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name

        val unreachableSince: Long? = when (conn) {
            is StreamConnectionState.Reconnecting -> {
                if ((nowMs - conn.disconnectedSinceMs) >= UNREACHABLE_THRESHOLD_MS) conn.disconnectedSinceMs else null
            }
            else -> null
        }

        val combinedReasons = buildList {
            if (baseStatus != null) addAll(baseStatus.degraded)
            if (unreachableSince != null && none { it.kind == unreachableKind }) {
                add(DegradedReasonState(kind = unreachableKind, since = unreachableSince))
            }
        }
            .filter { it.kind.isNotEmpty() && it.kind != DegradedKind.DEGRADED_KIND_UNSPECIFIED.name }
            .distinctBy { it.kind }
            .sortedWith(compareBy<DegradedReasonState>({ HubReducer.degradedPriority(it.kind) }, { it.kind }))

        val effectiveStatus = if (baseStatus != null) {
            baseStatus.copy(degraded = combinedReasons)
        } else if (combinedReasons.isNotEmpty()) {
            HubStatusState(degraded = combinedReasons)
        } else {
            null
        }

        val indicator = HubReducer.deriveHeaderIndicator(effectiveStatus)
        val retrySec = (conn as? StreamConnectionState.Reconnecting)?.retryInSeconds

        _snapshot.value = HubStatusUiSnapshot(
            status = effectiveStatus,
            connectionState = conn,
            indicator = indicator,
            activeReasons = combinedReasons,
            isHubReachable = conn is StreamConnectionState.Connected,
            retryInSeconds = retrySec,
        )
    }

    companion object {
        const val UNREACHABLE_THRESHOLD_MS: Long = 10_000L
        const val PRE_WINDOW_BANNER_LEAD_MS: Long = 30L * 60L * 1_000L
    }
}

// ---------- P28 First-Run Setup Read-Only Store (Dev Plan §7.18, §14.1, WP-210 step 5) ----------

data class SetupStepRecord(
    val index: Int,
    val key: String,
    val status: SetupStepStatus,
    val skippable: Boolean,
    val completedByName: String = "",
    val completedAtMs: Long? = null,
)

data class SetupReadOnlyState(
    val steps: List<SetupStepRecord> = defaultReadOnlySteps(),
    val complete: Boolean = false,
    val isLoading: Boolean = false,
    val errorMessage: String? = null,
) {
    companion object {
        /**
         * Normative 13 setup step keys in order (`contracts/proto/guildhall/v1/setup.proto`).
         */
        val CANONICAL_STEP_KEYS: List<String> = listOf(
            "organization",
            "hub_profile",
            "provider_accounts",
            "toolchains",
            "cleanup_policy",
            "roles_on_duty",
            "build_node",
            "archive_remote",
            "backup_target",
            "developer_accounts",
            "ups",
            "privacy_diagnostics",
            "budgets",
        )

        fun defaultReadOnlySteps(): List<SetupStepRecord> = CANONICAL_STEP_KEYS.mapIndexed { idx, key ->
            SetupStepRecord(
                index = idx + 1,
                key = key,
                status = SetupStepStatus.SETUP_STEP_STATUS_TODO,
                skippable = key in setOf("build_node", "developer_accounts", "ups", "budgets"),
            )
        }
    }
}

class SetupReadOnlyStore(
    private val fetchSetupState: suspend () -> GetSetupStateResponse,
) {
    private val _state = MutableStateFlow(SetupReadOnlyState())
    val state: StateFlow<SetupReadOnlyState> = _state.asStateFlow()

    suspend fun refresh() {
        _state.value = _state.value.copy(isLoading = true, errorMessage = null)
        try {
            val resp = fetchSetupState()
            val mapped = if (resp.stepsList.isEmpty()) {
                SetupReadOnlyState.defaultReadOnlySteps()
            } else {
                resp.stepsList.sortedBy { it.index }.map { st ->
                    SetupStepRecord(
                        index = st.index,
                        key = st.key,
                        status = st.status,
                        skippable = st.skippable,
                        completedByName = if (st.hasCompletedBy()) st.completedBy.name else "",
                        completedAtMs = if (st.hasCompletedAt()) st.completedAt else null,
                    )
                }
            }
            _state.value = SetupReadOnlyState(
                steps = mapped,
                complete = resp.complete,
                isLoading = false,
                errorMessage = null,
            )
        } catch (t: Throwable) {
            _state.value = _state.value.copy(
                isLoading = false,
                errorMessage = t.message ?: "Unable to load setup progress",
            )
        }
    }
}
