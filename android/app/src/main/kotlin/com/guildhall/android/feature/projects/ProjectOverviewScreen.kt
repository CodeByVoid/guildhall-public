package com.guildhall.android.feature.projects

import androidx.compose.foundation.clickable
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
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.BuildJobStatusCard
import com.guildhall.android.feature.common.RoleBadgePill
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.android.feature.home.resolveThreadStatusBadge
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.v1.ThreadVisibility
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_PROJECT_OVERVIEW = "p04_project_overview"
const val TEST_TAG_PROJECT_NEW_THREAD_BTN = "p04_new_thread_btn"
const val TEST_TAG_PROJECT_BOARD_BTN = "p04_board_btn"
const val TEST_TAG_PROJECT_GUILD_YAML = "p04_guild_yaml"
const val TEST_TAG_PROJECT_FILTER_PREFIX = "p04_filter_"
const val TEST_TAG_PROJECT_THREAD_PREFIX = "p04_thread_"

/**
 * P04 Project overview Screen (Dev Plan §10.4, §22 WP-211; Master Plan R25, R29, R50, D2):
 * - Header with project name, stage, effective role badge, and Unlimited budget display (R50)
 * - Primary actions: New thread (P06) and Board (P22)
 * - `guild.yaml` summary card
 * - Thread filters (All / Active / Waiting / Mine / Private) enforcing D2 private-thread isolation
 * - Active branch locks, Recent builds, and Open PRs
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun ProjectOverviewScreen(
    state: ProjectOverviewUiState,
    onSelectFilter: (ProjectOverviewThreadFilter) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onCancelJob: (String) -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val projectName = state.project?.name?.ifBlank { state.projectId } ?: state.projectId

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_PROJECT_OVERVIEW)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        // Project header + role badge + P06/P22 actions.
        item(key = "p04_header", contentType = "header") {
            GuildCard {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = projectName,
                        style = GuildTheme.typography.titleLarge,
                        color = colors.textPrimary,
                        modifier = Modifier.weight(1f),
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                    )
                    Spacer(modifier = Modifier.size(GuildSpacing.S2))
                    RoleBadgePill(roleSlug = state.effectiveRoleSlug)
                }

                Spacer(modifier = Modifier.height(GuildSpacing.S2))

                val budgetText = state.budgetCapMicro?.let { V6BuildQueuePresentation.formatMicroUsd(it) }
                    ?: guildString(L10nR.string.budget__unlimited)
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (state.guildYaml.stage.isNotBlank()) {
                        GuildStatusPill(
                            label = guildString(R.string.project_stage_label, state.guildYaml.stage),
                            tone = GuildBadgeTone.INFO,
                            icon = GuildIcon.PROJECTS,
                        )
                    }
                    GuildStatusPill(
                        label = guildString(R.string.project_budget_label, budgetText),
                        tone = GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.LEDGER,
                    )
                }

                Spacer(modifier = Modifier.height(GuildSpacing.S3))

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    Button(
                        onClick = { onNavigateRoute(GuildDeepLinkRoute.NewThread(projectId = state.projectId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_PROJECT_NEW_THREAD_BTN)
                            .heightIn(min = 48.dp)
                            .weight(1f),
                    ) {
                        GuildIconImage(
                            icon = GuildIcon.THREAD,
                            contentDescription = null,
                            modifier = Modifier.size(GuildSpacing.S4),
                        )
                        Spacer(modifier = Modifier.size(GuildSpacing.S1))
                        Text(
                            text = guildString(R.string.project_action_new_thread),
                            style = GuildTheme.typography.label,
                        )
                    }
                    OutlinedButton(
                        onClick = { onNavigateRoute(GuildDeepLinkRoute.ProjectBoard(state.projectId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_PROJECT_BOARD_BTN)
                            .heightIn(min = 48.dp)
                            .weight(1f),
                    ) {
                        GuildIconImage(
                            icon = GuildIcon.BOARD,
                            contentDescription = null,
                            modifier = Modifier.size(GuildSpacing.S4),
                        )
                        Spacer(modifier = Modifier.size(GuildSpacing.S1))
                        Text(
                            text = guildString(R.string.project_action_open_board),
                            style = GuildTheme.typography.label,
                        )
                    }
                }
            }
        }

        // guild.yaml summary card (R25).
        item(key = "p04_guild_yaml", contentType = "guild_yaml") {
            GuildCard(modifier = Modifier.testTag(TEST_TAG_PROJECT_GUILD_YAML).fillMaxWidth()) {
                Text(
                    text = guildString(R.string.project_guild_yaml_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Text(
                    text = guildString(R.string.project_default_branch, state.guildYaml.defaultBranch),
                    style = GuildTheme.typography.monoSmall,
                    color = colors.textSecondary,
                )
                Text(
                    text = guildString(R.string.project_default_backend, state.guildYaml.defaultBackend),
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    GuildStatusPill(
                        label = if (state.guildYaml.feishuSynced) {
                            guildString(R.string.project_feishu_linked)
                        } else {
                            guildString(R.string.project_feishu_unlinked)
                        },
                        tone = if (state.guildYaml.feishuSynced) GuildBadgeTone.SUCCESS else GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.CHECK_CIRCLE,
                    )
                    for (repoId in state.guildYaml.repositoryIds) {
                        GuildStatusPill(
                            label = repoId,
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.LIBRARY,
                        )
                    }
                }
            }
        }

        // Threads header + All / Active / Waiting / Mine / Private filters.
        item(key = "p04_threads_header", contentType = "threads_header") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                Text(
                    text = guildString(L10nR.string.project__overview__threads),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    FilterChip(
                        selected = state.threadFilter == ProjectOverviewThreadFilter.ALL,
                        onClick = { onSelectFilter(ProjectOverviewThreadFilter.ALL) },
                        label = { Text(guildString(R.string.project_filter_all), style = GuildTheme.typography.label) },
                        modifier = Modifier.testTag("${TEST_TAG_PROJECT_FILTER_PREFIX}all"),
                    )
                    FilterChip(
                        selected = state.threadFilter == ProjectOverviewThreadFilter.ACTIVE,
                        onClick = { onSelectFilter(ProjectOverviewThreadFilter.ACTIVE) },
                        label = { Text(guildString(R.string.project_filter_active), style = GuildTheme.typography.label) },
                        modifier = Modifier.testTag("${TEST_TAG_PROJECT_FILTER_PREFIX}active"),
                    )
                    FilterChip(
                        selected = state.threadFilter == ProjectOverviewThreadFilter.WAITING,
                        onClick = { onSelectFilter(ProjectOverviewThreadFilter.WAITING) },
                        label = { Text(guildString(R.string.project_filter_waiting), style = GuildTheme.typography.label) },
                        modifier = Modifier.testTag("${TEST_TAG_PROJECT_FILTER_PREFIX}waiting"),
                    )
                    FilterChip(
                        selected = state.threadFilter == ProjectOverviewThreadFilter.MINE,
                        onClick = { onSelectFilter(ProjectOverviewThreadFilter.MINE) },
                        label = { Text(guildString(R.string.project_filter_mine), style = GuildTheme.typography.label) },
                        modifier = Modifier.testTag("${TEST_TAG_PROJECT_FILTER_PREFIX}mine"),
                    )
                    FilterChip(
                        selected = state.threadFilter == ProjectOverviewThreadFilter.PRIVATE,
                        onClick = { onSelectFilter(ProjectOverviewThreadFilter.PRIVATE) },
                        label = { Text(guildString(R.string.project_filter_private), style = GuildTheme.typography.label) },
                        modifier = Modifier.testTag("${TEST_TAG_PROJECT_FILTER_PREFIX}private"),
                    )
                }
            }
        }

        if (state.filteredThreads.isEmpty()) {
            item(key = "p04_threads_empty", contentType = "empty_card") {
                GuildCard {
                    Text(
                        text = guildString(R.string.project_threads_empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        } else {
            items(
                items = state.filteredThreads,
                key = { "p04_thr_${it.id}" },
                contentType = { "thread_row" },
            ) { thread ->
                val isPrivate = thread.visibility == ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
                val (statusLabel, statusTone) = resolveThreadStatusBadge(thread.status)
                GuildCard(
                    modifier = Modifier
                        .testTag("$TEST_TAG_PROJECT_THREAD_PREFIX${thread.id}")
                        .fillMaxWidth()
                        .clickable { onNavigateRoute(GuildDeepLinkRoute.Thread(thread.id)) },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(
                            modifier = Modifier.weight(1f),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            Text(
                                text = thread.title.ifBlank { thread.id },
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                                maxLines = 2,
                                overflow = TextOverflow.Ellipsis,
                            )
                            Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                                if (thread.branch.isNotBlank()) {
                                    Text(
                                        text = thread.branch,
                                        style = GuildTheme.typography.monoSmall,
                                        color = colors.textSecondary,
                                    )
                                }
                                if (isPrivate) {
                                    GuildStatusPill(
                                        label = guildString(L10nR.string.thread__visibility__private),
                                        tone = GuildBadgeTone.NEUTRAL,
                                        icon = GuildIcon.PRIVACY,
                                    )
                                }
                            }
                        }
                        Spacer(modifier = Modifier.size(GuildSpacing.S2))
                        GuildStatusPill(
                            label = statusLabel,
                            tone = statusTone,
                            icon = GuildIcon.THREAD,
                        )
                    }
                }
            }
        }

        // Active branch locks.
        item(key = "p04_locks_header", contentType = "section_header") {
            Text(
                text = guildString(R.string.project_section_locks),
                style = GuildTheme.typography.title,
                color = colors.textPrimary,
            )
        }
        if (state.activeLocks.isEmpty()) {
            item(key = "p04_locks_empty", contentType = "empty_card") {
                GuildCard {
                    Text(
                        text = guildString(R.string.project_locks_empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        } else {
            items(
                items = state.activeLocks,
                key = { "p04_lock_${it.id}" },
                contentType = { "lock_row" },
            ) { lock ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            if (lock.holderThreadId.isNotBlank()) {
                                onNavigateRoute(GuildDeepLinkRoute.Thread(lock.holderThreadId))
                            }
                        },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(
                            modifier = Modifier.weight(1f),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            Text(
                                text = lock.resource,
                                style = GuildTheme.typography.mono,
                                color = colors.textPrimary,
                            )
                            Text(
                                text = guildString(
                                    R.string.project_lock_holder,
                                    lock.holderMemberName.ifBlank { lock.holderTurnId },
                                    lock.fencingToken,
                                ),
                                style = GuildTheme.typography.caption,
                                color = colors.textSecondary,
                            )
                        }
                        GuildStatusPill(
                            label = if (lock.expired) {
                                guildString(R.string.project_lock_expired)
                            } else {
                                guildString(R.string.project_lock_active)
                            },
                            tone = if (lock.expired) GuildBadgeTone.WARNING else GuildBadgeTone.INFO,
                            icon = GuildIcon.LOCK,
                        )
                    }
                }
            }
        }

        // Recent builds.
        item(key = "p04_builds_header", contentType = "section_header") {
            Text(
                text = guildString(R.string.project_section_recent_builds),
                style = GuildTheme.typography.title,
                color = colors.textPrimary,
            )
        }
        if (state.recentBuilds.isEmpty()) {
            item(key = "p04_builds_empty", contentType = "empty_card") {
                GuildCard {
                    Text(
                        text = guildString(R.string.project_builds_empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        } else {
            items(
                items = state.recentBuilds,
                key = { "p04_build_${it.id}" },
                contentType = { "build_card" },
            ) { job ->
                BuildJobStatusCard(
                    job = job,
                    projectName = projectName,
                    window = state.windowStatus,
                    queueManualWindow = state.queueManualWindow,
                    nowMs = state.nowMs,
                    zoneId = zoneId,
                    canCancel = true,
                    onCancel = { onCancelJob(job.id) },
                    onClick = {
                        if (job.threadId.isNotBlank()) {
                            onNavigateRoute(GuildDeepLinkRoute.Thread(job.threadId))
                        } else {
                            onNavigateRoute(GuildDeepLinkRoute.Job(job.id))
                        }
                    },
                )
            }
        }

        // Open PRs.
        item(key = "p04_prs_header", contentType = "section_header") {
            Text(
                text = guildString(R.string.project_section_open_prs),
                style = GuildTheme.typography.title,
                color = colors.textPrimary,
            )
        }
        if (state.openPrs.isEmpty()) {
            item(key = "p04_prs_empty", contentType = "empty_card") {
                GuildCard {
                    Text(
                        text = guildString(R.string.project_prs_empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        } else {
            items(
                items = state.openPrs,
                key = { "p04_pr_${it.id}" },
                contentType = { "pr_card" },
            ) { pr ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            if (pr.threadId.isNotBlank()) {
                                onNavigateRoute(GuildDeepLinkRoute.Thread(pr.threadId))
                            }
                        },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(
                            modifier = Modifier.weight(1f),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            Text(
                                text = pr.target.ifBlank { pr.id },
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                            )
                            if (pr.result.isNotBlank()) {
                                Text(
                                    text = pr.result,
                                    style = GuildTheme.typography.caption,
                                    color = colors.textSecondary,
                                )
                            }
                        }
                        GuildStatusPill(
                            label = pr.state.removePrefix("SIDE_EFFECT_STATE_").lowercase(),
                            tone = GuildBadgeTone.SUCCESS,
                            icon = GuildIcon.RUNS,
                        )
                    }
                }
            }
        }
    }
}
