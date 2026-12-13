package com.guildhall.android.feature.runs

import androidx.compose.foundation.BorderStroke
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
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Button
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.BuildJobStatusCard
import com.guildhall.android.feature.common.PrecomputedLogView
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.ApprovalState
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.SignedWithState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.v1.JobState
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffState
import com.guildhall.v1.WindowsSigningProviderKind
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_RUN_DETAIL_SCREEN = "p07_run_detail_screen"
const val TEST_TAG_RUN_FEISHU_ONLY_CARD = "p07_feishu_only_approval"
const val TEST_TAG_RUN_SIGNOFF_CARD = "p07_release_signoff_card"

data class RunStepUiItem(
    val index: Int,
    val kind: String,
    val title: String,
    val state: String,
    val detail: String = "",
    val refId: String = "",
)

data class RunSummaryUiItem(
    val id: String,
    val kind: String = "turn",
    val state: String = "completed",
    val projectId: String = "",
    val projectName: String = "",
    val threadId: String = "",
    val initiatorName: String = "",
    val backend: String = "",
    val model: String = "",
    val summary: String = "",
    val startedAtMs: Long? = null,
    val endedAtMs: Long? = null,
    val costMicro: Long = 0L,
    val windowsSigningProvider: String = "",
)

data class RunDetailUiState(
    val run: RunSummaryUiItem,
    val steps: List<RunStepUiItem> = emptyList(),
    val sideEffects: List<SideEffectRecord> = emptyList(),
    val jobs: List<BuildJobRecord> = emptyList(),
    val jobLogTails: Map<String, String> = emptyMap(),
    val feishuHeldApproval: ApprovalState? = null,
    val releaseSignOff: SignOffRequestRecord? = null,
    val currentMemberId: String = "",
    val window: WindowStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * Resolves V6 Windows signing artifact label per WP-193 / WP-205 / WP-212:
 * - provider `none` / `unsigned` -> `"Unsigned"` / `"未签名"`
 * - provider `self_signed_test` / `test_signed` -> `"Test-signed, internal only"` / `"测试签名，仅限内部使用"`
 */
enum class WindowsSigningBadgeKind {
    UNSIGNED,
    TEST_SIGNED,
    NONE,
}

object RunSigningFormatter {
    fun resolveWindowsSigningKind(signedWith: SignedWithState?, providerHint: String = ""): WindowsSigningBadgeKind {
        val raw = listOf(signedWith?.method.orEmpty(), signedWith?.label.orEmpty(), providerHint)
            .joinToString(" ")
            .lowercase()
        return when {
            raw.contains("self_signed_test") ||
                raw.contains("test_signed") ||
                raw.contains("test-signed") ||
                raw.contains(WindowsSigningProviderKind.WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST.name.lowercase()) ->
                WindowsSigningBadgeKind.TEST_SIGNED

            raw.contains("unsigned") ||
                raw.trim() == "none" ||
                signedWith?.method.equals("none", ignoreCase = true) ||
                providerHint.equals("none", ignoreCase = true) ||
                raw.contains(WindowsSigningProviderKind.WINDOWS_SIGNING_PROVIDER_KIND_NONE.name.lowercase()) ->
                WindowsSigningBadgeKind.UNSIGNED

            else -> WindowsSigningBadgeKind.NONE
        }
    }

    fun shortSha7(commitSha: String): String {
        val trimmed = commitSha.trim()
        return if (trimmed.length > 7) trimmed.substring(0, 7) else trimmed.ifBlank { "—" }
    }
}

/**
 * P07 Run detail (Dev Plan §14.1, §22 WP-212):
 * - Run summary, steps, side effects, job history (`ran_on`, exit code, artifacts,
 *   `"Signed with: <app> · <method> · devinfo <sha7>"`, V6 Windows `"Unsigned"` / `"Test-signed, internal only"`).
 * - Held release: Feishu-only link for non-release approvals (zero desktop Approve per R6) AND
 *   actionable release-manager sign-off (`SignOffRelease`).
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun RunDetailScreen(
    state: RunDetailUiState,
    onOpenJobWorkspace: (String) -> Unit = {},
    onOpenInFeishu: (String) -> Unit = {},
    onSignOffRelease: (requestId: String, decision: SignOffDecision) -> Unit = { _, _ -> },
    onCancelJob: (String) -> Unit = {},
    onRetryJob: (String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_RUN_DETAIL_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p07_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Run summary card
        item(key = "p07_summary") {
            GuildCard {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                        Text(
                            text = guildString(R.string.run_summary_title),
                            style = GuildTheme.typography.title,
                            color = colors.textPrimary,
                        )
                        Text(
                            text = state.run.id,
                            style = GuildTheme.typography.monoSmall,
                            color = colors.textSecondary,
                        )
                    }
                    GuildStatusPill(
                        label = state.run.state,
                        tone = runStateTone(state.run.state),
                        icon = GuildIcon.RUNS,
                    )
                }

                if (state.run.summary.isNotBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = state.run.summary,
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                }

                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (state.run.backend.isNotBlank()) {
                        GuildStatusPill(label = state.run.backend, tone = GuildBadgeTone.AI, icon = GuildIcon.AI_SPARKLE)
                    }
                    if (state.run.model.isNotBlank()) {
                        GuildStatusPill(label = state.run.model, tone = GuildBadgeTone.NEUTRAL)
                    }
                    if (state.run.startedAtMs != null && state.run.endedAtMs != null && state.run.endedAtMs >= state.run.startedAtMs) {
                        val sec = ((state.run.endedAtMs - state.run.startedAtMs) / 1000L).coerceAtLeast(0L)
                        GuildStatusPill(
                            label = "${guildString(L10nR.string.run__detail__duration)}: ${sec}s",
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.CLOCK_ETA,
                        )
                    }
                    if (state.run.costMicro > 0L) {
                        GuildStatusPill(
                            label = V6BuildQueuePresentation.formatMicroUsd(state.run.costMicro),
                            tone = GuildBadgeTone.NEUTRAL,
                        )
                    }
                }
            }
        }

        // Held release / Feishu-only approval card (V6 R6: ZERO desktop Approve button!)
        val feishuApproval = state.feishuHeldApproval
        if (feishuApproval != null) {
            item(key = "p07_feishu_approval") {
                val palette = GuildBadgeTone.WARNING.resolveColors()
                Surface(
                    modifier = Modifier
                        .testTag(TEST_TAG_RUN_FEISHU_ONLY_CARD)
                        .fillMaxWidth(),
                    shape = GuildRadii.CardShape,
                    color = palette.background,
                    border = BorderStroke(1.dp, palette.border),
                ) {
                    Column(
                        modifier = Modifier.padding(GuildSpacing.S4),
                        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    ) {
                        GuildStatusPill(
                            label = guildString(R.string.thread_approval_title),
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.SIGNING,
                        )
                        Text(
                            text = feishuApproval.summary.ifBlank { guildString(R.string.run_held_release_banner) },
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                        )
                        Text(
                            text = guildString(L10nR.string.thread__signoff__red_line_note),
                            style = GuildTheme.typography.caption,
                            color = colors.textSecondary,
                        )
                        OutlinedButton(
                            onClick = { onOpenInFeishu(feishuApproval.feishuInstance.ifBlank { feishuApproval.approvalId }) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(R.string.run_open_in_feishu),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }
                }
            }
        }

        // Actionable Release Manager Sign-off Card (WP-195 & R6 exception: release sign-off IS actionable on mobile)
        val signOff = state.releaseSignOff
        if (signOff != null) {
            item(key = "p07_release_signoff") {
                GuildCard(modifier = Modifier.testTag(TEST_TAG_RUN_SIGNOFF_CARD).fillMaxWidth()) {
                    GuildStatusPill(
                        label = guildString(L10nR.string.thread__signoff__title),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.SIGNING,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = "${signOff.appKey} · v${signOff.version} (#${signOff.buildNumber})",
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(R.string.thread_signoff_signers, signOff.signers.size, signOff.requiredSigners.coerceAtLeast(1)),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    if (signOff.state == SignOffState.SIGN_OFF_STATE_PENDING.name || signOff.state.isBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                            Button(
                                onClick = { onSignOffRelease(signOff.requestId, SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(text = guildString(L10nR.string.thread__signoff__action), style = GuildTheme.typography.label)
                            }
                            OutlinedButton(
                                onClick = { onSignOffRelease(signOff.requestId, SignOffDecision.SIGN_OFF_DECISION_DECLINE) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = guildString(L10nR.string.thread__signoff__decline),
                                    style = GuildTheme.typography.label,
                                    color = colors.statusCritical,
                                )
                            }
                        }
                    }
                }
            }
        }

        // Steps section
        item(key = "p07_steps_header") {
            Text(
                text = guildString(R.string.run_steps_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        if (state.steps.isEmpty()) {
            item(key = "p07_steps_empty") {
                GuildEmptyState(message = guildString(R.string.run_no_steps), icon = GuildIcon.RUNS)
            }
        } else {
            items(items = state.steps, key = { "step_${it.index}_${it.refId}" }) { step ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = "${step.index}. ${step.title}",
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                            maxLines = 2,
                            overflow = TextOverflow.Ellipsis,
                        )
                        GuildStatusPill(label = step.state, tone = runStateTone(step.state))
                    }
                    if (step.detail.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(
                            text = step.detail,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textSecondary,
                        )
                    }
                }
            }
        }

        // Side effects section
        item(key = "p07_se_header") {
            Text(
                text = guildString(R.string.run_side_effects_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        if (state.sideEffects.isEmpty()) {
            item(key = "p07_se_empty") {
                GuildEmptyState(message = guildString(R.string.run_no_side_effects), icon = GuildIcon.CHECK_CIRCLE)
            }
        } else {
            items(items = state.sideEffects, key = { "se_${it.id}" }) { se ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = "${se.kind} · ${se.target}",
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                        )
                        GuildStatusPill(
                            label = se.state.removePrefix("SIDE_EFFECT_STATE_").lowercase(),
                            tone = if (se.state.contains("UNCERTAIN")) GuildBadgeTone.WARNING else GuildBadgeTone.SUCCESS,
                        )
                    }
                    if (se.result.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(text = se.result, style = GuildTheme.typography.caption, color = colors.textSecondary)
                    }
                }
            }
        }

        // Job history section with ran_on, exit_code, artifacts, Signed with, and V6 Windows signing badges
        item(key = "p07_jobs_header") {
            Text(
                text = guildString(R.string.run_job_history_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        items(items = state.jobs, key = { "job_${it.id}" }) { job ->
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                BuildJobStatusCard(
                    job = job,
                    projectName = state.run.projectName,
                    window = state.window,
                    queueManualWindow = state.queueManualWindow,
                    nowMs = state.nowMs,
                    zoneId = zoneId,
                    logTailText = state.jobLogTails[job.id],
                    canCancel = state.currentMemberId.isBlank() || job.initiatorId == state.currentMemberId,
                    onCancel = { onCancelJob(job.id) },
                    onRetry = { onRetryJob(job.id) },
                    onClick = { onOpenJobWorkspace(job.id) },
                )

                // Detailed job metadata card: ran_on, exit_code, Signed with, Windows signing badge, artifacts
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                    ) {
                        val ranOnText = job.ranOn.ifBlank {
                            val r = V6BuildQueuePresentation.resolveRoute(job, state.window, locale, zoneId)
                            if (r.arg.isNotBlank()) "${r.kind.removePrefix("ROUTE_KIND_").lowercase()}: ${r.arg}" else "hub"
                        }
                        GuildStatusPill(
                            label = "${guildString(L10nR.string.run__detail__ran_on)}: $ranOnText",
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.BUILD_NODE,
                        )
                        job.exitCode?.let { code ->
                            GuildStatusPill(
                                label = guildString(R.string.run_exit_code, code),
                                tone = if (code == 0) GuildBadgeTone.SUCCESS else GuildBadgeTone.CRITICAL,
                            )
                        }
                        if (job.state == JobState.JOB_STATE_HELD.name) {
                            GuildStatusPill(
                                label = guildString(R.string.home_job_state_held),
                                tone = GuildBadgeTone.WARNING,
                                icon = GuildIcon.SIGNING,
                            )
                        }
                    }

                    // Signed with: <app> · <method> · devinfo <sha7>
                    val signed = job.signedWith
                    val winKind = RunSigningFormatter.resolveWindowsSigningKind(signed, state.run.windowsSigningProvider)
                    if (signed != null && (signed.appKey.isNotBlank() || signed.method.isNotBlank() || signed.devinfoCommit.isNotBlank())) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Text(
                            text = guildString(
                                R.string.run_signed_with_format,
                                signed.appKey.ifBlank { job.appKey.ifBlank { "app" } },
                                signed.method.ifBlank { "—" },
                                RunSigningFormatter.shortSha7(signed.devinfoCommit),
                            ),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                        )
                    }

                    // V6 Windows signing artifact badges (WP-193 / WP-205 / WP-212)
                    if (winKind != WindowsSigningBadgeKind.NONE) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        val winLabel = when (winKind) {
                            WindowsSigningBadgeKind.UNSIGNED -> guildString(L10nR.string.signing__windows__unsigned)
                            WindowsSigningBadgeKind.TEST_SIGNED -> guildString(L10nR.string.signing__windows__test_signed)
                            WindowsSigningBadgeKind.NONE -> ""
                        }
                        GuildStatusPill(
                            label = winLabel,
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.SIGNING,
                        )
                    }

                    // Artifacts list
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = guildString(L10nR.string.run__detail__artifacts),
                        style = GuildTheme.typography.label,
                        color = colors.textSecondary,
                    )
                    if (job.artifacts.isEmpty()) {
                        Text(
                            text = guildString(R.string.run_no_artifacts),
                            style = GuildTheme.typography.caption,
                            color = colors.textMuted,
                        )
                    } else {
                        for (art in job.artifacts) {
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(top = GuildSpacing.S1),
                                horizontalArrangement = Arrangement.SpaceBetween,
                            ) {
                                Text(
                                    text = art.name,
                                    style = GuildTheme.typography.monoSmall,
                                    color = colors.textPrimary,
                                    modifier = Modifier.weight(1f),
                                )
                                Text(
                                    text = RunSigningFormatter.shortSha7(art.sha256),
                                    style = GuildTheme.typography.monoSmall,
                                    color = colors.textMuted,
                                )
                            }
                        }
                    }

                    val logTail = state.jobLogTails[job.id]
                    if (!logTail.isNullOrBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        PrecomputedLogView(logId = "p07_${job.id}", logText = logTail)
                    }
                }
            }
        }
    }
}

internal fun runStateTone(state: String): GuildBadgeTone {
    val lower = state.lowercase()
    return when {
        lower.contains("fail") || lower.contains("error") || lower.contains("timeout") -> GuildBadgeTone.CRITICAL
        lower.contains("run") || lower.contains("active") -> GuildBadgeTone.AI
        lower.contains("wait") || lower.contains("hold") || lower.contains("held") || lower.contains("interrupt") -> GuildBadgeTone.WARNING
        lower.contains("complete") || lower.contains("succeed") || lower.contains("done") || lower.contains("pass") -> GuildBadgeTone.SUCCESS
        else -> GuildBadgeTone.NEUTRAL
    }
}
