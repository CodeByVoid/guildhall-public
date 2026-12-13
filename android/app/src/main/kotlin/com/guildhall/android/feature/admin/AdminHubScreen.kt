package com.guildhall.android.feature.admin

import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildProfileChip
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildPlural
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.AlertRecord
import com.guildhall.core.model.BuildNodeRecord
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.net.GuildRpcClient
import com.guildhall.v1.AckAlertRequest
import com.guildhall.v1.AssignAlertRequest
import com.guildhall.v1.DrainBuildNodeRequest
import com.guildhall.v1.KillSwitchRequest
import com.guildhall.v1.PauseQueueRequest
import com.guildhall.v1.ResumeQueueRequest
import com.guildhall.v1.Role
import com.guildhall.v1.RunHeavyJobsNowRequest
import kotlinx.coroutines.launch
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_ADMIN_HUB_SCREEN = "p18_admin_hub_screen"
const val TEST_TAG_ADMIN_STATUS_STRIP = "p18_status_strip"
const val TEST_TAG_ADMIN_EMERGENCY_DIALOG = "p18_emergency_confirm_dialog"
const val TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN = "p18_emergency_confirm_btn"
const val TEST_TAG_ADMIN_EMERGENCY_FEEDBACK = "p18_emergency_feedback"
const val TEST_TAG_ADMIN_KILL_STOP_INPUT = "p18_kill_stop_input"

enum class AdminHubTab(val slug: String) {
    HEALTH("health"),
    QUEUE("queue"),
    STORAGE("storage"),
    WALLS("walls"),
    DIAGNOSTICS("diagnostics");

    companion object {
        fun fromSlug(slug: String?): AdminHubTab =
            entries.firstOrNull { it.slug.equals(slug?.trim(), ignoreCase = true) } ?: HEALTH
    }
}

sealed interface EmergencyActionCommand {
    data class AckAlert(val alertId: String, val alertTitle: String) : EmergencyActionCommand
    data class AssignAlert(val alertId: String, val alertTitle: String, val toMemberId: String, val toMemberName: String) : EmergencyActionCommand
    data object PauseQueue : EmergencyActionCommand
    data object ResumeQueue : EmergencyActionCommand
    data object RunHeavyJobsNow : EmergencyActionCommand
    data class DrainOrEnableNode(val nodeId: String, val nodeName: String, val enable: Boolean) : EmergencyActionCommand
    data class ToggleKillSwitch(val turnOn: Boolean, val scope: String) : EmergencyActionCommand
}

/**
 * Strictly live-only gateway for the 5 allowed P18 Level-E emergency actions (7 RPCs).
 * NEVER writes to `OutboxManager` (Dev Plan §2.7, §16.11, WP-195, WP-213).
 */
interface EmergencyAdminGateway {
    suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm)
    suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm)
    suspend fun pauseQueue(confirm: EmergencyConfirm)
    suspend fun resumeQueue(confirm: EmergencyConfirm)
    suspend fun runHeavyJobsNow(confirm: EmergencyConfirm)
    suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm)
    suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm)
}

class RpcEmergencyAdminGateway(private val rpc: GuildRpcClient) : EmergencyAdminGateway {
    override suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm) {
        rpc.ackAlert(
            AckAlertRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setAlertId(alertId)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm) {
        rpc.assignAlert(
            AssignAlertRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setAlertId(alertId)
                .setToMemberId(toMemberId)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun pauseQueue(confirm: EmergencyConfirm) {
        rpc.pauseQueue(
            PauseQueueRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun resumeQueue(confirm: EmergencyConfirm) {
        rpc.resumeQueue(
            ResumeQueueRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun runHeavyJobsNow(confirm: EmergencyConfirm) {
        rpc.runHeavyJobsNow(
            RunHeavyJobsNowRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm) {
        rpc.drainBuildNode(
            DrainBuildNodeRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setNodeId(nodeId)
                .setEnable(enable)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }

    override suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm) {
        rpc.killSwitch(
            KillSwitchRequest.newBuilder()
                .setIdempotencyKey(confirm.idempotencyKey)
                .setOn(on)
                .setScope(scope)
                .setReauth(confirm.toReauthProto())
                .build(),
        )
    }
}

data class AdminWallUiItem(
    val id: String,
    val name: String,
    val mode: String,
    val scope: String,
    val online: Boolean,
)

data class AdminDiagnosticGroupUiItem(
    val stackHash: String,
    val errorCode: String,
    val count: Int,
    val platforms: String,
)

data class AdminHubUiState(
    val initialTab: AdminHubTab = AdminHubTab.HEALTH,
    val isOnline: Boolean = true,
    val deviceId: String = "dev_android",
    val currentMember: MemberRecord? = null,
    val hubStatus: HubStatusState = HubStatusState(),
    val alerts: List<AlertRecord> = emptyList(),
    val assignTargets: List<Pair<String, String>> = emptyList(),
    val buildNodes: List<BuildNodeRecord> = emptyList(),
    val cloudRunnerSummaries: List<String> = emptyList(),
    val archiveRemoteSummary: String = "",
    val backupTargetsSummary: List<String> = emptyList(),
    val walls: List<AdminWallUiItem> = emptyList(),
    val diagnosticGroups: List<AdminDiagnosticGroupUiItem> = emptyList(),
    val highlightAlertId: String? = null,
) {
    val isSuperAdminOrOwner: Boolean
        get() = currentMember?.isOwner == true ||
            currentMember?.roles?.any {
                it.role == Role.ROLE_SUPER_ADMIN.name || it.role.equals("super_admin", ignoreCase = true)
            } == true

    val isAdmin: Boolean
        get() = isSuperAdminOrOwner ||
            currentMember?.roles?.any {
                it.role == Role.ROLE_ADMIN.name || it.role.equals("admin", ignoreCase = true)
            } == true
}

/**
 * P18 Admin · Hub and operations at V6 **Level E** (Dev Plan §14.1, §22 WP-195/WP-213, R36):
 * - Always-visible Status Strip (neutral `"8 GB baseline"`/`"16 GB"`/`"24 GB+"` chip, memory, disk, UPS, alerts, on-duty)
 * - Five tabs (`Health and alerts`, `Queue and nodes`, `Storage, archive and backups`, `Walls`, `Diagnostics`)
 * - ONLY the 5 emergency actions are writable (`AckAlert`/`AssignAlert`, Pause/Resume queue,
 *   `"Run heavy jobs now"`, Drain/Enable build node, Kill switch [releasing `all` requires `super_admin`])
 * - Every emergency action requires: online check (refuses offline with 0 outbox writes!) ->
 *   exact WP-195 confirmation sheet -> `BiometricPrompt` (`BIOMETRIC_STRONG or DEVICE_CREDENTIAL`) ->
 *   Keystore-signed `EmergencyConfirm` -> live RPC
 * - Every other control is strictly read-only with `"Continue on desktop"` / `"请在桌面端继续"`.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AdminHubScreen(
    state: AdminHubUiState,
    authenticator: EmergencyBiometricAuthenticator,
    gateway: EmergencyAdminGateway,
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current
    val scope = rememberCoroutineScope()

    var activeTab by rememberSaveable(state.initialTab) { mutableStateOf(state.initialTab) }
    var searchQuery by rememberSaveable { mutableStateOf("") }
    var pendingCommand by remember { mutableStateOf<EmergencyActionCommand?>(null) }
    var killStopInput by remember { mutableStateOf("") }
    var feedbackMessage by remember { mutableStateOf<String?>(null) }
    var feedbackTone by remember { mutableStateOf(GuildBadgeTone.INFO) }

    val offlineMsg = guildString(L10nR.string.admin__emergency__offline)
    val cancelledMsg = guildString(L10nR.string.admin__emergency__cancelled)
    val noLockMsg = guildString(L10nR.string.emergency__no_screen_lock)
    val superRequiredMsg = guildString(R.string.admin_emergency_kill_super_required)
    val confirmedMsg = guildString(R.string.admin_emergency_confirmed)
    val reauthTitle = guildString(L10nR.string.emergency__reauth__again)

    fun requestEmergencyAction(cmd: EmergencyActionCommand) {
        feedbackMessage = null
        // Strict offline refusal: ZERO outbox writes, ZERO RPC calls!
        if (!state.isOnline) {
            feedbackMessage = offlineMsg
            feedbackTone = GuildBadgeTone.CRITICAL
            return
        }
        // V6 R36: Releasing kill switch scope `all` requires super_admin (or owner).
        if (cmd is EmergencyActionCommand.ToggleKillSwitch && !cmd.turnOn && cmd.scope == "all" && !state.isSuperAdminOrOwner) {
            feedbackMessage = superRequiredMsg
            feedbackTone = GuildBadgeTone.CRITICAL
            return
        }
        killStopInput = ""
        pendingCommand = cmd
    }

    // WP-195 Confirmation Sheet -> BiometricPrompt -> Live RPC
    val cmd = pendingCommand
    if (cmd != null) {
        val confirmBody = emergencyConfirmText(cmd)
        val requiresStopWord = cmd is EmergencyActionCommand.ToggleKillSwitch && cmd.turnOn
        val stopWordMatches = !requiresStopWord ||
            killStopInput.trim().equals("STOP", ignoreCase = true) ||
            killStopInput.trim() == "停止"

        AlertDialog(
            modifier = Modifier.testTag(TEST_TAG_ADMIN_EMERGENCY_DIALOG),
            onDismissRequest = {
                pendingCommand = null
                feedbackMessage = cancelledMsg
                feedbackTone = GuildBadgeTone.NEUTRAL
            },
            title = {
                Text(
                    text = guildString(L10nR.string.common__confirm),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    Text(
                        text = confirmBody,
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                    if (requiresStopWord) {
                        OutlinedTextField(
                            value = killStopInput,
                            onValueChange = { killStopInput = it },
                            placeholder = { Text(guildString(L10nR.string.admin__emergency__kill__type_word)) },
                            singleLine = true,
                            modifier = Modifier
                                .testTag(TEST_TAG_ADMIN_KILL_STOP_INPUT)
                                .fillMaxWidth(),
                        )
                    }
                }
            },
            confirmButton = {
                Button(
                    enabled = stopWordMatches,
                    onClick = {
                        val actionToRun = cmd
                        pendingCommand = null
                        if (!state.isOnline) {
                            feedbackMessage = offlineMsg
                            feedbackTone = GuildBadgeTone.CRITICAL
                            return@Button
                        }
                        val procedure = when (actionToRun) {
                            is EmergencyActionCommand.AckAlert -> EmergencyProcedures.ACK_ALERT
                            is EmergencyActionCommand.AssignAlert -> EmergencyProcedures.ASSIGN_ALERT
                            EmergencyActionCommand.PauseQueue -> EmergencyProcedures.PAUSE_QUEUE
                            EmergencyActionCommand.ResumeQueue -> EmergencyProcedures.RESUME_QUEUE
                            EmergencyActionCommand.RunHeavyJobsNow -> EmergencyProcedures.RUN_HEAVY_JOBS_NOW
                            is EmergencyActionCommand.DrainOrEnableNode -> EmergencyProcedures.DRAIN_BUILD_NODE
                            is EmergencyActionCommand.ToggleKillSwitch -> EmergencyProcedures.KILL_SWITCH
                        }
                        val idempotencyKey = GuildUUIDv7.generate()
                        scope.launch {
                            when (
                                val authRes = authenticator.authenticateAndSign(
                                    EmergencyReauthRequest(
                                        procedure = procedure,
                                        idempotencyKey = idempotencyKey,
                                        title = reauthTitle,
                                        subtitle = confirmBody,
                                        deviceId = state.deviceId,
                                    ),
                                )
                            ) {
                                is EmergencyReauthResult.Success -> {
                                    runCatching {
                                        when (actionToRun) {
                                            is EmergencyActionCommand.AckAlert ->
                                                gateway.ackAlert(actionToRun.alertId, authRes.confirm)
                                            is EmergencyActionCommand.AssignAlert ->
                                                gateway.assignAlert(actionToRun.alertId, actionToRun.toMemberId, authRes.confirm)
                                            EmergencyActionCommand.PauseQueue ->
                                                gateway.pauseQueue(authRes.confirm)
                                            EmergencyActionCommand.ResumeQueue ->
                                                gateway.resumeQueue(authRes.confirm)
                                            EmergencyActionCommand.RunHeavyJobsNow ->
                                                gateway.runHeavyJobsNow(authRes.confirm)
                                            is EmergencyActionCommand.DrainOrEnableNode ->
                                                gateway.drainOrEnableNode(actionToRun.nodeId, actionToRun.enable, authRes.confirm)
                                            is EmergencyActionCommand.ToggleKillSwitch ->
                                                gateway.killSwitch(actionToRun.turnOn, actionToRun.scope, authRes.confirm)
                                        }
                                    }.onSuccess {
                                        feedbackMessage = confirmedMsg
                                        feedbackTone = GuildBadgeTone.SUCCESS
                                    }.onFailure { err ->
                                        feedbackMessage = err.message ?: offlineMsg
                                        feedbackTone = GuildBadgeTone.CRITICAL
                                    }
                                }
                                EmergencyReauthResult.Cancelled -> {
                                    feedbackMessage = cancelledMsg
                                    feedbackTone = GuildBadgeTone.NEUTRAL
                                }
                                EmergencyReauthResult.NoDeviceCredential -> {
                                    feedbackMessage = noLockMsg
                                    feedbackTone = GuildBadgeTone.WARNING
                                }
                                is EmergencyReauthResult.Error -> {
                                    feedbackMessage = authRes.message
                                    feedbackTone = GuildBadgeTone.CRITICAL
                                }
                            }
                        }
                    },
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.testTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN),
                ) {
                    Text(guildString(L10nR.string.common__confirm), style = GuildTheme.typography.label)
                }
            },
            dismissButton = {
                TextButton(
                    onClick = {
                        pendingCommand = null
                        feedbackMessage = cancelledMsg
                        feedbackTone = GuildBadgeTone.NEUTRAL
                    },
                ) {
                    Text(guildString(L10nR.string.common__cancel), style = GuildTheme.typography.label)
                }
            },
        )
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_ADMIN_HUB_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p18_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Always-visible Status Strip (V6-13 neutral profile chip, memory, disk, UPS, alerts, on-duty)
        item(key = "p18_status_strip") {
            AdminStatusStripCard(
                status = state.hubStatus,
                zoneId = zoneId,
                modifier = Modifier.testTag(TEST_TAG_ADMIN_STATUS_STRIP),
            )
        }

        // Feedback banner for offline refusal / biometric cancel / super_admin denial / success
        if (!feedbackMessage.isNullOrBlank()) {
            item(key = "p18_feedback") {
                GuildStatusPill(
                    label = feedbackMessage!!,
                    tone = feedbackTone,
                    icon = if (feedbackTone == GuildBadgeTone.SUCCESS) GuildIcon.CHECK_CIRCLE else GuildIcon.ALERT_WARNING,
                    modifier = Modifier.testTag(TEST_TAG_ADMIN_EMERGENCY_FEEDBACK),
                )
            }
        }

        // In-page search + 5 tabs
        item(key = "p18_search_and_tabs") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                OutlinedTextField(
                    value = searchQuery,
                    onValueChange = { searchQuery = it },
                    placeholder = { Text(guildString(L10nR.string.admin__p18__search)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    AdminHubTab.entries.forEach { tab ->
                        val label = when (tab) {
                            AdminHubTab.HEALTH -> guildString(L10nR.string.admin__p18__tab__health)
                            AdminHubTab.QUEUE -> guildString(L10nR.string.admin__p18__tab__queue)
                            AdminHubTab.STORAGE -> guildString(L10nR.string.admin__p18__tab__storage)
                            AdminHubTab.WALLS -> guildString(L10nR.string.admin__p18__tab__walls)
                            AdminHubTab.DIAGNOSTICS -> guildString(L10nR.string.admin__p18__tab__diagnostics)
                        }
                        FilterChip(
                            selected = activeTab == tab,
                            onClick = { activeTab = tab },
                            label = { Text(label) },
                        )
                    }
                }
            }
        }

        when (activeTab) {
            AdminHubTab.HEALTH -> {
                item(key = "p18_alerts_header") {
                    Text(
                        text = guildString(L10nR.string.admin__alerts__title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                }
                val q = searchQuery.trim().lowercase()
                val filteredAlerts = state.alerts.filter {
                    q.isEmpty() || it.titleKey.lowercase().contains(q) || it.kind.lowercase().contains(q) || it.id.lowercase().contains(q)
                }
                if (filteredAlerts.isEmpty()) {
                    item(key = "p18_alerts_empty") {
                        GuildEmptyState(
                            message = guildString(L10nR.string.admin__strip__no_alerts),
                            icon = GuildIcon.CHECK_CIRCLE,
                        )
                    }
                } else {
                    items(items = filteredAlerts, key = { "alr_${it.id}" }) { alert ->
                        val firstAssignee = state.assignTargets.firstOrNull() ?: ("mem_admin_2" to "On-duty Admin")
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                horizontalArrangement = Arrangement.SpaceBetween,
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Text(
                                    text = alert.titleKey.ifBlank { alert.kind.ifBlank { alert.id } },
                                    style = GuildTheme.typography.headline,
                                    color = colors.textPrimary,
                                    modifier = Modifier.weight(1f),
                                )
                                GuildStatusPill(
                                    label = alert.severity.removePrefix("ALERT_SEVERITY_").lowercase(),
                                    tone = if (alert.severity.contains("CRITICAL", true)) GuildBadgeTone.CRITICAL else GuildBadgeTone.WARNING,
                                    icon = GuildIcon.ALERT_WARNING,
                                )
                            }
                            Spacer(modifier = Modifier.height(GuildSpacing.S2))
                            Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                                Button(
                                    onClick = {
                                        requestEmergencyAction(
                                            EmergencyActionCommand.AckAlert(
                                                alertId = alert.id,
                                                alertTitle = alert.titleKey.ifBlank { alert.kind },
                                            ),
                                        )
                                    },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(L10nR.string.admin__alerts__ack), style = GuildTheme.typography.label)
                                }
                                OutlinedButton(
                                    onClick = {
                                        requestEmergencyAction(
                                            EmergencyActionCommand.AssignAlert(
                                                alertId = alert.id,
                                                alertTitle = alert.titleKey.ifBlank { alert.kind },
                                                toMemberId = firstAssignee.first,
                                                toMemberName = firstAssignee.second,
                                            ),
                                        )
                                    },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(L10nR.string.admin__alerts__assign), style = GuildTheme.typography.label)
                                }
                            }
                        }
                    }
                }

                // Non-emergency P18 Health controls stay strictly read-only with "Continue on desktop"
                item(key = "p18_health_desktop_only") {
                    DesktopOnlyBanner(
                        title = guildString(L10nR.string.admin__continue_on_desktop),
                        subtitle = guildString(R.string.admin_desktop_only_hint),
                    )
                }
            }

            AdminHubTab.QUEUE -> {
                // Emergency actions: Pause/Resume queue, Run heavy jobs now, Kill switch
                item(key = "p18_queue_emergency") {
                    val queuePaused = state.hubStatus.queue?.paused == true
                    val ksOn = state.hubStatus.killSwitch?.on == true
                    val ksScope = state.hubStatus.killSwitch?.scope?.ifBlank { "all" } ?: "all"
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Text(
                            text = guildString(R.string.admin_emergency_section),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        FlowRow(
                            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        ) {
                            if (queuePaused) {
                                Button(
                                    onClick = { requestEmergencyAction(EmergencyActionCommand.ResumeQueue) },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(R.string.admin_emergency_resume_queue_btn), style = GuildTheme.typography.label)
                                }
                            } else {
                                Button(
                                    onClick = { requestEmergencyAction(EmergencyActionCommand.PauseQueue) },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(R.string.admin_emergency_pause_queue_btn), style = GuildTheme.typography.label)
                                }
                            }

                            OutlinedButton(
                                onClick = { requestEmergencyAction(EmergencyActionCommand.RunHeavyJobsNow) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(guildString(L10nR.string.admin__window__run_now), style = GuildTheme.typography.label)
                            }

                            OutlinedButton(
                                onClick = {
                                    requestEmergencyAction(
                                        EmergencyActionCommand.ToggleKillSwitch(turnOn = !ksOn, scope = ksScope),
                                    )
                                },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = if (ksOn) {
                                        guildString(R.string.admin_emergency_kill_off_btn)
                                    } else {
                                        guildString(R.string.admin_emergency_kill_on_btn)
                                    },
                                    style = GuildTheme.typography.label,
                                    color = colors.statusCritical,
                                )
                            }
                        }
                    }
                }

                // Build nodes with Drain / Enable emergency actions
                item(key = "p18_nodes_header") {
                    Text(
                        text = guildString(L10nR.string.admin__nodes__title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                }
                items(items = state.buildNodes, key = { "node_${it.id}" }) { node ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Column(modifier = Modifier.weight(1f)) {
                                Text(text = node.name.ifBlank { node.id }, style = GuildTheme.typography.headline, color = colors.textPrimary)
                                Text(text = "${node.os}/${node.arch} · ${node.state}", style = GuildTheme.typography.caption, color = colors.textSecondary)
                            }
                            if (node.enabled) {
                                OutlinedButton(
                                    onClick = {
                                        requestEmergencyAction(
                                            EmergencyActionCommand.DrainOrEnableNode(
                                                nodeId = node.id,
                                                nodeName = node.name.ifBlank { node.id },
                                                enable = false,
                                            ),
                                        )
                                    },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(R.string.admin_emergency_drain_btn), style = GuildTheme.typography.label)
                                }
                            } else {
                                Button(
                                    onClick = {
                                        requestEmergencyAction(
                                            EmergencyActionCommand.DrainOrEnableNode(
                                                nodeId = node.id,
                                                nodeName = node.name.ifBlank { node.id },
                                                enable = true,
                                            ),
                                        )
                                    },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(guildString(R.string.admin_emergency_enable_btn), style = GuildTheme.typography.label)
                                }
                            }
                        }
                    }
                }

                // Non-emergency window edit & cloud runners read-only
                item(key = "p18_queue_readonly") {
                    DesktopOnlyBanner(
                        title = guildString(L10nR.string.admin__continue_on_desktop),
                        subtitle = guildString(R.string.admin_desktop_only_hint),
                    )
                }
            }

            AdminHubTab.STORAGE -> {
                item(key = "p18_storage_readonly") {
                    Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3)) {
                        DesktopOnlyBanner(
                            title = guildString(L10nR.string.admin__continue_on_desktop),
                            subtitle = guildString(R.string.admin_desktop_only_hint),
                        )
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Text(
                                text = guildString(L10nR.string.admin__storage__archive__title),
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                            )
                            Text(
                                text = state.archiveRemoteSummary.ifBlank { guildString(L10nR.string.admin__storage__archive__empty) },
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textSecondary,
                            )
                        }
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Text(
                                text = guildString(L10nR.string.admin__storage__backup__title),
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                            )
                            if (state.backupTargetsSummary.isEmpty()) {
                                Text(
                                    text = guildString(L10nR.string.admin__storage__backup__empty),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textSecondary,
                                )
                            } else {
                                for (target in state.backupTargetsSummary) {
                                    Text(text = target, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                                }
                            }
                        }
                    }
                }
            }

            AdminHubTab.WALLS -> {
                item(key = "p18_walls_readonly") {
                    Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3)) {
                        DesktopOnlyBanner(
                            title = guildString(L10nR.string.admin__continue_on_desktop),
                            subtitle = guildString(L10nR.string.admin__walls__on_hub),
                        )
                        if (state.walls.isEmpty()) {
                            GuildEmptyState(message = guildString(L10nR.string.admin__walls__empty), icon = GuildIcon.WALL)
                        } else {
                            for (w in state.walls) {
                                GuildCard(modifier = Modifier.fillMaxWidth()) {
                                    Row(
                                        modifier = Modifier.fillMaxWidth(),
                                        horizontalArrangement = Arrangement.SpaceBetween,
                                        verticalAlignment = Alignment.CenterVertically,
                                    ) {
                                        Column {
                                            Text(text = w.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                                            Text(text = "${w.mode} · ${w.scope}", style = GuildTheme.typography.caption, color = colors.textSecondary)
                                        }
                                        GuildStatusPill(
                                            label = if (w.online) guildString(L10nR.string.admin__nodes__state__online) else guildString(L10nR.string.admin__nodes__state__offline),
                                            tone = if (w.online) GuildBadgeTone.SUCCESS else GuildBadgeTone.NEUTRAL,
                                            icon = GuildIcon.WALL,
                                        )
                                    }
                                }
                            }
                        }
                    }
                }
            }

            AdminHubTab.DIAGNOSTICS -> {
                item(key = "p18_diag_readonly") {
                    DesktopOnlyBanner(
                        title = guildString(L10nR.string.admin__continue_on_desktop),
                        subtitle = guildString(R.string.admin_desktop_only_hint),
                    )
                }
                if (state.diagnosticGroups.isEmpty()) {
                    item(key = "p18_diag_empty") {
                        GuildEmptyState(
                            message = guildString(L10nR.string.admin__diag__empty, "90"),
                            icon = GuildIcon.DIAGNOSTICS,
                        )
                    }
                } else {
                    items(items = state.diagnosticGroups, key = { "diag_${it.stackHash}" }) { grp ->
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                horizontalArrangement = Arrangement.SpaceBetween,
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(modifier = Modifier.weight(1f)) {
                                    Text(text = grp.errorCode, style = GuildTheme.typography.headline, color = colors.textPrimary)
                                    Text(text = "${grp.platforms} · ${grp.stackHash.take(8)}", style = GuildTheme.typography.monoSmall, color = colors.textSecondary)
                                }
                                GuildStatusPill(label = "×${grp.count}", tone = GuildBadgeTone.WARNING, icon = GuildIcon.DIAGNOSTICS)
                            }
                        }
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AdminStatusStripCard(
    status: HubStatusState,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val locale = LocalGuildLocale.current
    val profileName = status.profile?.name?.lowercase().orEmpty()
    val profileChipText = when (profileName) {
        "standard" -> guildString(L10nR.string.hub__profile__chip__standard)
        "plus" -> guildString(L10nR.string.hub__profile__chip__plus)
        else -> guildString(L10nR.string.hub__profile__chip__lean)
    }

    val memPercent = status.memory?.let { mem ->
        if (mem.totalBytes > 0L) ((mem.usedBytes * 100L) / mem.totalBytes).toInt().coerceIn(0, 100) else 0
    } ?: 0
    val diskPercent = status.disk?.usedPercent ?: 0
    val openAlerts = status.alerts?.open ?: 0
    val ups = status.ups
    val upsLabel = when {
        ups == null || !ups.present -> guildString(L10nR.string.admin__strip__ups__none)
        ups.onBattery -> guildString(L10nR.string.admin__strip__ups__battery, ups.percent.toString())
        else -> guildString(L10nR.string.admin__strip__ups__mains)
    }
    val onDuty = status.onDuty
    val onDutyLabel = if (onDuty != null && onDuty.rosterConfigured && onDuty.primary != null) {
        val untilClock = GuildFormatters.formatClockTime(onDuty.primary!!.until, locale, use24Hour = true, zoneId = zoneId)
        guildString(L10nR.string.admin__strip__on_duty, onDuty.primary!!.name, untilClock)
    } else {
        guildString(L10nR.string.admin__strip__no_roster)
    }

    GuildCard(modifier = modifier.fillMaxWidth()) {
        FlowRow(
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            // Strictly NEUTRAL profile chip ("8 GB baseline" never warning color, Master Plan V6-13)
            GuildProfileChip(label = profileChipText)
            GuildStatusPill(
                label = guildString(R.string.admin_strip_memory, memPercent),
                tone = if (status.memory?.pressure?.contains("CRITICAL", true) == true) GuildBadgeTone.CRITICAL else GuildBadgeTone.NEUTRAL,
            )
            GuildStatusPill(
                label = guildString(R.string.admin_strip_disk, diskPercent),
                tone = if (diskPercent >= 90) GuildBadgeTone.WARNING else GuildBadgeTone.NEUTRAL,
            )
            GuildStatusPill(
                label = upsLabel,
                tone = if (ups?.onBattery == true) GuildBadgeTone.WARNING else GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.UPS_BATTERY,
            )
            GuildStatusPill(
                label = if (openAlerts == 0) {
                    guildString(L10nR.string.admin__strip__no_alerts)
                } else {
                    guildPlural(L10nR.plurals.admin__alerts__count, openAlerts, openAlerts)
                },
                tone = if (openAlerts > 0) GuildBadgeTone.WARNING else GuildBadgeTone.SUCCESS,
                icon = GuildIcon.ALERT_WARNING,
            )
            GuildStatusPill(
                label = onDutyLabel,
                tone = GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.ON_DUTY,
            )
        }
    }
}

@Composable
private fun emergencyConfirmText(cmd: EmergencyActionCommand): String = when (cmd) {
    is EmergencyActionCommand.AckAlert -> guildString(L10nR.string.admin__emergency__ack__confirm, cmd.alertTitle)
    is EmergencyActionCommand.AssignAlert -> guildString(L10nR.string.admin__emergency__assign__confirm, cmd.alertTitle, cmd.toMemberName)
    EmergencyActionCommand.PauseQueue -> guildString(R.string.admin_emergency_sheet_pause)
    EmergencyActionCommand.ResumeQueue -> guildString(R.string.admin_emergency_sheet_resume)
    EmergencyActionCommand.RunHeavyJobsNow -> guildString(R.string.admin_emergency_sheet_run_heavy)
    is EmergencyActionCommand.DrainOrEnableNode -> if (cmd.enable) {
        guildString(R.string.admin_emergency_sheet_enable, cmd.nodeName)
    } else {
        guildString(R.string.admin_emergency_sheet_drain, cmd.nodeName)
    }
    is EmergencyActionCommand.ToggleKillSwitch -> {
        val stateWord = if (cmd.turnOn) guildString(R.string.admin_emergency_state_on) else guildString(R.string.admin_emergency_state_off)
        guildString(R.string.admin_emergency_sheet_kill, stateWord, cmd.scope)
    }
}
