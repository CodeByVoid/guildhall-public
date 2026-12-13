package com.guildhall.android.feature.home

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
import androidx.compose.foundation.layout.padding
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
import com.guildhall.android.feature.common.ExclusiveWindowBannerCard
import com.guildhall.android.feature.common.MemoryPressureBannerCard
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.ThreadVisibility
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_HOME_SCREEN = "p02_home_screen"
const val TEST_TAG_HOME_MY_JOBS = "p02_home_my_jobs"
const val TEST_TAG_HOME_NEW_THREAD_BTN = "p02_home_new_thread_btn"
const val TEST_TAG_HOME_THREAD_PREFIX = "p02_home_thread_"

/**
 * P02 Home Screen (Dev Plan §4.7, §10.4, §19.19, WP-204/WP-211):
 * - Greeting & quick actions (New thread, Projects, Inbox, Runs)
 * - V6 Exclusive window banner (dynamic `{start}`, `{end}`, `{countdown}`, zero literals)
 * - V6 Memory-pressure banner when short of memory
 * - Live "My jobs" strip with state, queue position, route (`hub`/`node:`/`cloud:`/`heavy_window`),
 *   nullable ETA (`etaAt != null` only), and manual "Run heavy jobs now" attribution
 * - Pending release sign-offs (if any)
 * - Recent threads with filter chips (All / Shared / Private) enforcing D2 private-thread isolation
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun HomeScreen(
    state: HomeUiState,
    onSelectFilter: (HomeThreadFilter) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenProjectsTab: () -> Unit,
    onOpenInboxTab: () -> Unit,
    onOpenRunsTab: () -> Unit,
    onCancelJob: (String) -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_HOME_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (state.memberName.isNotBlank()) {
            item(key = "home_greeting", contentType = "greeting") {
                Text(
                    text = guildString(L10nR.string.home__greeting, state.memberName),
                    style = GuildTheme.typography.titleLarge,
                    color = colors.textPrimary,
                )
            }
        }

        // Quick actions bar (touch targets >= 48 dp per §10.4).
        item(key = "home_quick_actions", contentType = "quick_actions") {
            GuildCard {
                Text(
                    text = guildString(R.string.home_quick_actions),
                    style = GuildTheme.typography.label,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    Button(
                        onClick = { onNavigateRoute(GuildDeepLinkRoute.NewThread()) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_HOME_NEW_THREAD_BTN)
                            .heightIn(min = 48.dp),
                    ) {
                        GuildIconImage(
                            icon = GuildIcon.THREAD,
                            contentDescription = null,
                            modifier = Modifier.size(GuildSpacing.S4),
                        )
                        Spacer(modifier = Modifier.size(GuildSpacing.S1))
                        Text(
                            text = guildString(R.string.home_action_new_thread),
                            style = GuildTheme.typography.label,
                        )
                    }
                    OutlinedButton(
                        onClick = onOpenProjectsTab,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.home_action_projects),
                            style = GuildTheme.typography.label,
                        )
                    }
                    OutlinedButton(
                        onClick = onOpenInboxTab,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.home_action_inbox),
                            style = GuildTheme.typography.label,
                        )
                    }
                    OutlinedButton(
                        onClick = onOpenRunsTab,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.home_action_runs),
                            style = GuildTheme.typography.label,
                        )
                    }
                }
            }
        }

        // V6 Dynamic Exclusive Window Banner (30 min before start or during window).
        val windowBanner = state.windowBanner
        if (windowBanner != null) {
            item(key = "home_window_banner", contentType = "window_banner") {
                ExclusiveWindowBannerCard(banner = windowBanner)
            }
        }

        // V6 Memory-pressure banner when hub is short of memory.
        val memPressure = state.memoryPressure
        if (memPressure != null) {
            item(key = "home_memory_banner", contentType = "memory_banner") {
                MemoryPressureBannerCard(model = memPressure)
            }
        }

        // Live "My jobs" strip (subscribed to buildq / me / hub).
        item(key = "home_my_jobs_header", contentType = "section_header") {
            Row(
                modifier = Modifier
                    .testTag(TEST_TAG_HOME_MY_JOBS)
                    .fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = guildString(R.string.home_my_jobs_title),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
                GuildStatusPill(
                    label = state.myJobs.size.toString(),
                    tone = if (state.myJobs.isNotEmpty()) GuildBadgeTone.INFO else GuildBadgeTone.NEUTRAL,
                    icon = GuildIcon.BUILD_QUEUE,
                )
            }
        }

        if (state.myJobs.isEmpty()) {
            item(key = "home_my_jobs_empty", contentType = "empty_card") {
                GuildCard {
                    Text(
                        text = guildString(R.string.home_my_jobs_empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        } else {
            items(
                items = state.myJobs,
                key = { "home_job_${it.id}" },
                contentType = { "job_card" },
            ) { job ->
                BuildJobStatusCard(
                    job = job,
                    projectName = state.projectNamesById[job.projectId],
                    window = state.windowStatus,
                    queueManualWindow = state.queueManualWindow,
                    nowMs = state.nowMs,
                    zoneId = zoneId,
                    canCancel = state.memberId.isEmpty() || job.initiatorId.isEmpty() || job.initiatorId == state.memberId,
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

        // Pending release sign-offs (R6: never labelled Approve).
        if (state.pendingSignoffs.isNotEmpty()) {
            item(key = "home_signoffs_header", contentType = "section_header") {
                Text(
                    text = guildString(L10nR.string.home__pending_signoffs),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
            }
            items(
                items = state.pendingSignoffs,
                key = { "home_signoff_${it.requestId}" },
                contentType = { "signoff_card" },
            ) { req ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            if (req.threadId.isNotBlank()) {
                                onNavigateRoute(GuildDeepLinkRoute.Thread(req.threadId))
                            }
                        },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f)) {
                            Text(
                                text = guildString(L10nR.string.thread__signoff__title),
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                            )
                            Text(
                                text = "${req.appKey} · ${req.version} (#${req.buildNumber})",
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textSecondary,
                            )
                        }
                        GuildStatusPill(
                            label = guildString(L10nR.string.thread__signoff__action),
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.SIGNING,
                        )
                    }
                }
            }
        }

        // Recent threads header + All / Shared / Private filter chips.
        item(key = "home_threads_header", contentType = "section_header") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                Text(
                    text = guildString(R.string.home_recent_threads),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
                FlowRow(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    FilterChip(
                        selected = state.threadFilter == HomeThreadFilter.ALL,
                        onClick = { onSelectFilter(HomeThreadFilter.ALL) },
                        label = { Text(guildString(R.string.home_filter_all), style = GuildTheme.typography.label) },
                    )
                    FilterChip(
                        selected = state.threadFilter == HomeThreadFilter.SHARED,
                        onClick = { onSelectFilter(HomeThreadFilter.SHARED) },
                        label = { Text(guildString(R.string.home_filter_shared), style = GuildTheme.typography.label) },
                    )
                    FilterChip(
                        selected = state.threadFilter == HomeThreadFilter.PRIVATE,
                        onClick = { onSelectFilter(HomeThreadFilter.PRIVATE) },
                        label = { Text(guildString(R.string.home_filter_private), style = GuildTheme.typography.label) },
                    )
                }
            }
        }

        if (state.filteredThreads.isEmpty()) {
            item(key = "home_threads_empty", contentType = "empty_state") {
                GuildEmptyState(
                    message = guildString(L10nR.string.home__empty),
                    icon = GuildIcon.HOME,
                )
            }
        } else {
            items(
                items = state.filteredThreads,
                key = { "home_thr_${it.id}" },
                contentType = { "thread_row" },
            ) { thread ->
                HomeThreadRowCard(
                    thread = thread,
                    projectName = state.projectNamesById[thread.projectId],
                    onClick = { onNavigateRoute(GuildDeepLinkRoute.Thread(thread.id)) },
                )
            }
        }
    }
}

@Composable
private fun HomeThreadRowCard(
    thread: ThreadRecord,
    projectName: String?,
    onClick: () -> Unit,
) {
    val colors = GuildTheme.colors
    val isPrivate = thread.visibility == ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
    val (statusLabel, statusTone) = resolveThreadStatusBadge(thread.status)

    GuildCard(
        modifier = Modifier
            .testTag("$TEST_TAG_HOME_THREAD_PREFIX${thread.id}")
            .fillMaxWidth()
            .clickable(onClick = onClick),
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
                Row(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    if (!projectName.isNullOrBlank()) {
                        Text(
                            text = projectName,
                            style = GuildTheme.typography.caption,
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

@Composable
internal fun resolveThreadStatusBadge(status: String): Pair<String, GuildBadgeTone> = when (status) {
    ThreadStatus.THREAD_STATUS_RUNNING.name -> guildString(L10nR.string.thread__status__running) to GuildBadgeTone.AI
    ThreadStatus.THREAD_STATUS_NEEDS_INPUT.name -> guildString(R.string.thread_status_needs_input) to GuildBadgeTone.WARNING
    ThreadStatus.THREAD_STATUS_WAITING.name -> guildString(R.string.thread_status_waiting) to GuildBadgeTone.WARNING
    ThreadStatus.THREAD_STATUS_INTERRUPTED.name -> guildString(L10nR.string.thread__status__interrupted) to GuildBadgeTone.CRITICAL
    ThreadStatus.THREAD_STATUS_STOPPED.name -> guildString(R.string.thread_status_stopped) to GuildBadgeTone.NEUTRAL
    ThreadStatus.THREAD_STATUS_DONE.name -> guildString(L10nR.string.thread__status__done) to GuildBadgeTone.SUCCESS
    ThreadStatus.THREAD_STATUS_ARCHIVED.name -> guildString(R.string.thread_status_archived) to GuildBadgeTone.NEUTRAL
    else -> guildString(R.string.thread_status_idle) to GuildBadgeTone.NEUTRAL
}
