package com.guildhall.android.feature.runs

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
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
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.BuildJobStatusCard
import com.guildhall.android.feature.common.ExclusiveWindowBannerCard
import com.guildhall.android.feature.common.PrecomputedLogView
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualWindowState
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_BUILD_WORKSPACE_SCREEN = "p08_build_workspace_screen"
const val TEST_TAG_BUILD_WS_DESKTOP_BANNER = "p08_continue_on_desktop_banner"

data class WorkspaceFileDiffItem(
    val path: String,
    val changeKind: String = "modified",
    val additions: Int = 0,
    val deletions: Int = 0,
    val diffLines: List<String> = emptyList(),
)

data class BuildWorkspaceUiState(
    val jobId: String,
    val worktreeBranch: String = "",
    val files: List<WorkspaceFileDiffItem> = emptyList(),
    val buildLogText: String = "",
    val queueJobs: List<BuildJobRecord> = emptyList(),
    val hubStatus: HubStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val currentMemberId: String = "",
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * P08 Build workspace (Read-only on Android per Dev Plan §14.1, WP-212):
 * - `"Continue on desktop"` / `"请在桌面端继续"` banner
 * - Live build queue strip (`hub` / `node:` / `cloud:` / dynamic window `{start}`, `{end}`, `{countdown}`, Cancel own job)
 * - Read-only file tree and unified diff viewer
 * - `PrecomputedLogView` (`TextView` + `PrecomputedTextCompat`) build log viewer
 */
@Composable
fun BuildWorkspaceScreen(
    state: BuildWorkspaceUiState,
    onCancelJob: (String) -> Unit = {},
    onOpenRunDetail: (String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current
    var selectedPath by rememberSaveable(state.jobId) { mutableStateOf(state.files.firstOrNull()?.path.orEmpty()) }
    val selectedFile = state.files.firstOrNull { it.path == selectedPath } ?: state.files.firstOrNull()

    val hasQueuedHeavy = state.queueJobs.any { V6BuildQueuePresentation.isHeavyJob(it) && V6BuildQueuePresentation.isActiveJobState(it.state) }
    val windowBanner = V6BuildQueuePresentation.resolveWindowBanner(
        hubStatus = state.hubStatus,
        hasQueuedHeavyJob = hasQueuedHeavy,
        queueManualWindow = state.queueManualWindow,
        nowMs = state.nowMs,
        locale = locale,
        zoneId = zoneId,
    )

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_BUILD_WORKSPACE_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p08_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Read-only "Continue on desktop" banner (exact WP-212/WP-205 requirement)
        item(key = "p08_desktop_banner") {
            DesktopOnlyBanner(
                title = guildString(L10nR.string.admin__continue_on_desktop),
                subtitle = guildString(R.string.build_ws_readonly_hint),
                modifier = Modifier.testTag(TEST_TAG_BUILD_WS_DESKTOP_BANNER),
            )
        }

        if (windowBanner != null) {
            item(key = "p08_window_banner") {
                ExclusiveWindowBannerCard(banner = windowBanner)
            }
        }

        // Live build queue strip
        item(key = "p08_queue_header") {
            Text(
                text = guildString(R.string.build_ws_live_queue),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        items(items = state.queueJobs, key = { "q_${it.id}" }) { job ->
            BuildJobStatusCard(
                job = job,
                window = state.hubStatus?.window,
                queueManualWindow = state.queueManualWindow,
                nowMs = state.nowMs,
                zoneId = zoneId,
                canCancel = state.currentMemberId.isBlank() || job.initiatorId == state.currentMemberId,
                onCancel = { onCancelJob(job.id) },
                onClick = { onOpenRunDetail(job.id) },
            )
        }

        // Read-only file tree
        item(key = "p08_files_header") {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = guildString(R.string.build_ws_file_tree),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                if (state.worktreeBranch.isNotBlank()) {
                    GuildStatusPill(label = state.worktreeBranch, tone = GuildBadgeTone.NEUTRAL, icon = GuildIcon.LOCK)
                }
            }
        }
        items(items = state.files, key = { "file_${it.path}" }) { file ->
            val isSelected = selectedFile?.path == file.path
            GuildCard(
                elevated = isSelected,
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { selectedPath = file.path },
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = file.path,
                        style = GuildTheme.typography.monoSmall,
                        color = if (isSelected) colors.brandPrimary else colors.textPrimary,
                        modifier = Modifier.weight(1f),
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                        if (file.additions > 0) {
                            GuildStatusPill(label = "+${file.additions}", tone = GuildBadgeTone.SUCCESS)
                        }
                        if (file.deletions > 0) {
                            GuildStatusPill(label = "-${file.deletions}", tone = GuildBadgeTone.CRITICAL)
                        }
                    }
                }
            }
        }

        // Read-only diff viewer
        if (selectedFile != null) {
            item(key = "p08_diff_viewer") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(
                        text = "${guildString(R.string.build_ws_diff_viewer)} · ${selectedFile.path}",
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Surface(
                        modifier = Modifier.fillMaxWidth(),
                        shape = GuildRadii.InputShape,
                        color = colors.terminalBackground,
                        border = BorderStroke(1.dp, colors.terminalBorder),
                    ) {
                        Column(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(GuildSpacing.S3),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            for (line in selectedFile.diffLines) {
                                val lineColor = when {
                                    line.startsWith("+") && !line.startsWith("+++") -> colors.statusSuccess
                                    line.startsWith("-") && !line.startsWith("---") -> colors.statusCritical
                                    line.startsWith("@@") -> colors.statusInfo
                                    else -> colors.terminalText
                                }
                                Text(
                                    text = line,
                                    style = GuildTheme.typography.monoSmall,
                                    color = lineColor,
                                )
                            }
                        }
                    }
                }
            }
        }

        // PrecomputedTextCompat build log viewer
        if (state.buildLogText.isNotBlank()) {
            item(key = "p08_build_log") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(
                        text = guildString(L10nR.string.run__detail__logs),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    PrecomputedLogView(
                        logId = "p08_${state.jobId}",
                        logText = state.buildLogText,
                    )
                }
            }
        }
    }
}
