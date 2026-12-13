package com.guildhall.android.feature.runs

import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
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
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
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
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.WindowStatusState
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_RUNS_HISTORY_SCREEN = "p12_runs_history_screen"

enum class RunsKindFilter { ALL, TURN, AUTOMATION, REPORT }
enum class RunsStateFilter { ALL, RUNNING, COMPLETED, FAILED }

data class RunsHistoryUiState(
    val runs: List<RunSummaryUiItem> = emptyList(),
    val queueJobs: List<BuildJobRecord> = emptyList(),
    val currentMemberId: String = "",
    val hasNextPage: Boolean = false,
    val window: WindowStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * P12 Runs history (Dev Plan §14.1, §4.7, WP-212):
 * - Live build queue strip with route labels (`hub`, `node:`, `cloud:`, dynamic window) & Cancel own jobs
 * - Multi-axis filters (kind, state, backend/executor)
 * - Paginated runs list with click-through to P07 Run detail and P08 Build workspace
 */
@Composable
fun RunsHistoryScreen(
    state: RunsHistoryUiState,
    onOpenRun: (String) -> Unit,
    onOpenJob: (String) -> Unit,
    onCancelJob: (String) -> Unit = {},
    onLoadMore: () -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var kindFilter by rememberSaveable { mutableStateOf(RunsKindFilter.ALL) }
    var stateFilter by rememberSaveable { mutableStateOf(RunsStateFilter.ALL) }
    var backendFilter by rememberSaveable { mutableStateOf("") }

    val availableBackends = state.runs.map { it.backend }.filter { it.isNotBlank() }.distinct().sorted()
    val filteredRuns = state.runs.filter { run ->
        val matchesKind = when (kindFilter) {
            RunsKindFilter.ALL -> true
            RunsKindFilter.TURN -> run.kind.equals("turn", ignoreCase = true)
            RunsKindFilter.AUTOMATION -> run.kind.equals("automation", ignoreCase = true)
            RunsKindFilter.REPORT -> run.kind.equals("report", ignoreCase = true)
        }
        val matchesState = when (stateFilter) {
            RunsStateFilter.ALL -> true
            RunsStateFilter.RUNNING -> run.state.contains("run", ignoreCase = true)
            RunsStateFilter.COMPLETED -> run.state.contains("complete", ignoreCase = true) || run.state.contains("succeed", ignoreCase = true)
            RunsStateFilter.FAILED -> run.state.contains("fail", ignoreCase = true)
        }
        val matchesBackend = backendFilter.isBlank() || run.backend.equals(backendFilter, ignoreCase = true)
        matchesKind && matchesState && matchesBackend
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_RUNS_HISTORY_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        // Live build queue section
        if (state.queueJobs.isNotEmpty()) {
            item(key = "p12_queue_header") {
                Text(
                    text = guildString(L10nR.string.build__workspace__queue),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.queueJobs, key = { "p12_job_${it.id}" }) { job ->
                BuildJobStatusCard(
                    job = job,
                    window = state.window,
                    queueManualWindow = state.queueManualWindow,
                    nowMs = state.nowMs,
                    zoneId = zoneId,
                    canCancel = state.currentMemberId.isBlank() || job.initiatorId == state.currentMemberId,
                    onCancel = { onCancelJob(job.id) },
                    onClick = { onOpenJob(job.id) },
                )
            }
        }

        // Multi-axis filter strips
        item(key = "p12_filters") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    FilterChip(
                        selected = kindFilter == RunsKindFilter.ALL,
                        onClick = { kindFilter = RunsKindFilter.ALL },
                        label = { Text(guildString(R.string.runs_filter_kind_all)) },
                    )
                    FilterChip(
                        selected = kindFilter == RunsKindFilter.TURN,
                        onClick = { kindFilter = RunsKindFilter.TURN },
                        label = { Text(guildString(R.string.runs_filter_kind_turn)) },
                    )
                    FilterChip(
                        selected = kindFilter == RunsKindFilter.AUTOMATION,
                        onClick = { kindFilter = RunsKindFilter.AUTOMATION },
                        label = { Text(guildString(R.string.runs_filter_kind_automation)) },
                    )
                    FilterChip(
                        selected = kindFilter == RunsKindFilter.REPORT,
                        onClick = { kindFilter = RunsKindFilter.REPORT },
                        label = { Text(guildString(R.string.runs_filter_kind_report)) },
                    )
                }

                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    FilterChip(
                        selected = stateFilter == RunsStateFilter.ALL,
                        onClick = { stateFilter = RunsStateFilter.ALL },
                        label = { Text(guildString(R.string.runs_filter_state_all)) },
                    )
                    FilterChip(
                        selected = stateFilter == RunsStateFilter.RUNNING,
                        onClick = { stateFilter = RunsStateFilter.RUNNING },
                        label = { Text(guildString(R.string.runs_filter_state_running)) },
                    )
                    FilterChip(
                        selected = stateFilter == RunsStateFilter.COMPLETED,
                        onClick = { stateFilter = RunsStateFilter.COMPLETED },
                        label = { Text(guildString(R.string.runs_filter_state_completed)) },
                    )
                    FilterChip(
                        selected = stateFilter == RunsStateFilter.FAILED,
                        onClick = { stateFilter = RunsStateFilter.FAILED },
                        label = { Text(guildString(R.string.runs_filter_state_failed)) },
                    )
                    if (availableBackends.isNotEmpty()) {
                        FilterChip(
                            selected = backendFilter.isBlank(),
                            onClick = { backendFilter = "" },
                            label = { Text(guildString(R.string.runs_filter_backend_all)) },
                        )
                        for (b in availableBackends) {
                            FilterChip(
                                selected = backendFilter == b,
                                onClick = { backendFilter = b },
                                label = { Text(b) },
                            )
                        }
                    }
                }
            }
        }

        if (filteredRuns.isEmpty()) {
            item(key = "p12_empty") {
                GuildEmptyState(
                    message = guildString(L10nR.string.runs__history__empty),
                    icon = GuildIcon.RUNS,
                )
            }
        } else {
            items(items = filteredRuns, key = { "p12_run_${it.id}" }) { run ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onOpenRun(run.id) },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f)) {
                            Text(
                                text = run.summary.ifBlank { run.id },
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                                maxLines = 2,
                                overflow = TextOverflow.Ellipsis,
                            )
                            Text(
                                text = listOf(run.projectName, run.backend, run.kind).filter { it.isNotBlank() }.joinToString(" · "),
                                style = GuildTheme.typography.caption,
                                color = colors.textSecondary,
                            )
                        }
                        GuildStatusPill(label = run.state, tone = runStateTone(run.state), icon = GuildIcon.RUNS)
                    }
                }
            }
        }

        if (state.hasNextPage) {
            item(key = "p12_load_more") {
                OutlinedButton(
                    onClick = onLoadMore,
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(min = 48.dp),
                ) {
                    Text(text = guildString(R.string.runs_load_more), style = GuildTheme.typography.label)
                }
            }
        }
    }
}
