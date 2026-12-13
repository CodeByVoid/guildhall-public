package com.guildhall.android.feature.analytics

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
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildPlural
import com.guildhall.core.l10n.guildString
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_TEAM_TODAY_SCREEN = "p14_team_dashboard_screen"
const val TEST_TAG_TEAM_DRILLDOWN_SCREEN = "p15_team_drilldown_screen"

data class TeamMemberTodayUiItem(
    val memberId: String,
    val name: String,
    val activeMinutes: Int,
    val prompts: Int,
    val turns: Int,
    val jobs: Int,
    val focusUntilMs: Long? = null,
)

data class TeamProjectTodayUiItem(
    val projectId: String,
    val name: String,
    val turns: Int,
    val jobs: Int,
    val failedJobs: Int,
    val spendMicro: Long,
)

data class TeamDashboardUiState(
    val date: String = "",
    val activeTimeEnabled: Boolean = true, // V6 Q17: ON by default!
    val members: List<TeamMemberTodayUiItem> = emptyList(),
    val projects: List<TeamProjectTodayUiItem> = emptyList(),
    val nowMs: Long = System.currentTimeMillis(),
)

data class DrilldownDayUiItem(
    val date: String,
    val activeMinutes: Int,
    val prompts: Int,
    val turns: Int,
    val jobs: Int,
    val spendMicro: Long,
)

data class TeamDrilldownUiState(
    val subjectTitle: String,
    val activeTimeEnabled: Boolean = true, // V6 Q17: ON by default!
    val focusUntilMs: Long? = null,
    val days: List<DrilldownDayUiItem> = emptyList(),
    val sharedThreadIds: List<String> = emptyList(), // Private threads strictly excluded (D2)
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * P14 Team dashboard · Today (Dev Plan §14.1, §22 WP-213/WP-220):
 * - Active time shown ON by default (`activeTimeEnabled = true`); replaced cleanly by
 *   `"Active time is not recorded on this hub"` / `"本中枢未记录活跃时间"` ONLY when turned off!
 * - Zero private threads (D2). Click member or project to drill down to P15.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun TeamDashboardTodayScreen(
    state: TeamDashboardUiState,
    onOpenMemberDrilldown: (memberId: String) -> Unit = {},
    onOpenProjectDrilldown: (projectId: String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_TEAM_TODAY_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p14_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Summary KPI header
        item(key = "p14_summary") {
            val totalBuilds = state.projects.sumOf { it.jobs }
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = "${guildString(L10nR.string.page__p14__title)}${if (state.date.isNotBlank()) " · ${state.date}" else ""}",
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    GuildStatusPill(
                        label = guildPlural(L10nR.plurals.team__dashboard__active_members, state.members.size, state.members.size),
                        tone = GuildBadgeTone.INFO,
                        icon = GuildIcon.LEDGER,
                    )
                    GuildStatusPill(
                        label = guildPlural(L10nR.plurals.team__dashboard__builds_today, totalBuilds, totalBuilds),
                        tone = GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.BUILD_QUEUE,
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Text(
                    text = guildString(R.string.team_no_private_notice),
                    style = GuildTheme.typography.caption,
                    color = colors.textMuted,
                )
            }
        }

        // If active time was explicitly turned off by admin, show exact V6 replacement message
        if (!state.activeTimeEnabled) {
            item(key = "p14_active_time_off") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    GuildStatusPill(
                        label = guildString(R.string.active_time_not_recorded),
                        tone = GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.PRIVACY,
                    )
                }
            }
        }

        // Members list
        item(key = "p14_members_header") {
            Text(
                text = guildString(R.string.team_members_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        items(items = state.members, key = { "tm_${it.memberId}" }) { m ->
            GuildCard(
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { onOpenMemberDrilldown(m.memberId) },
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(text = m.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                    if (m.focusUntilMs != null && m.focusUntilMs > state.nowMs) {
                        val clock = GuildFormatters.formatClockTime(m.focusUntilMs, locale, use24Hour = true, zoneId = zoneId)
                        GuildStatusPill(
                            label = guildString(R.string.team_focus_until, clock),
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.BELL,
                        )
                    }
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (state.activeTimeEnabled) {
                        GuildStatusPill(
                            label = guildString(R.string.team_metric_active_min, m.activeMinutes),
                            tone = GuildBadgeTone.INFO,
                            icon = GuildIcon.CLOCK_ETA,
                        )
                    }
                    GuildStatusPill(label = guildString(R.string.team_metric_prompts, m.prompts), tone = GuildBadgeTone.NEUTRAL)
                    GuildStatusPill(label = guildString(R.string.team_metric_turns, m.turns), tone = GuildBadgeTone.NEUTRAL)
                    GuildStatusPill(label = guildString(R.string.team_metric_jobs, m.jobs), tone = GuildBadgeTone.NEUTRAL)
                }
            }
        }

        // Projects list
        item(key = "p14_projects_header") {
            Text(
                text = guildString(R.string.team_projects_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        items(items = state.projects, key = { "tp_${it.projectId}" }) { p ->
            GuildCard(
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { onOpenProjectDrilldown(p.projectId) },
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(text = p.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                    GuildStatusPill(
                        label = V6BuildQueuePresentation.formatMicroUsd(p.spendMicro),
                        tone = GuildBadgeTone.NEUTRAL,
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                Text(
                    text = "${guildString(R.string.team_metric_turns, p.turns)} · ${guildString(R.string.team_metric_jobs, p.jobs)}",
                    style = GuildTheme.typography.caption,
                    color = colors.textSecondary,
                )
            }
        }
    }
}

/**
 * P15 Team dashboard · Drill-down (Dev Plan §14.1, §22 WP-213/WP-220):
 * - Daily breakdown for a member or project; active time ON by default and replaced cleanly
 *   when disabled; strict zero private-thread isolation.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun TeamDrilldownScreen(
    state: TeamDrilldownUiState,
    onOpenThread: (String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_TEAM_DRILLDOWN_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p15_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p15_header") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(text = state.subjectTitle, style = GuildTheme.typography.title, color = colors.textPrimary)
                if (state.focusUntilMs != null && state.focusUntilMs > state.nowMs) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    val clock = GuildFormatters.formatClockTime(state.focusUntilMs, locale, use24Hour = true, zoneId = zoneId)
                    GuildStatusPill(
                        label = guildString(R.string.team_focus_until, clock),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.BELL,
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                Text(
                    text = guildString(R.string.team_no_private_notice),
                    style = GuildTheme.typography.caption,
                    color = colors.textMuted,
                )
            }
        }

        if (!state.activeTimeEnabled) {
            item(key = "p15_active_off") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(
                        text = guildString(R.string.active_time_not_recorded),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        }

        item(key = "p15_days_header") {
            Text(
                text = guildString(R.string.team_drilldown_series),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        items(items = state.days, key = { "day_${it.date}" }) { day ->
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(text = day.date, style = GuildTheme.typography.headline, color = colors.textPrimary)
                    Text(
                        text = V6BuildQueuePresentation.formatMicroUsd(day.spendMicro),
                        style = GuildTheme.typography.monoSmall,
                        color = colors.textSecondary,
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (state.activeTimeEnabled) {
                        GuildStatusPill(
                            label = guildString(R.string.team_metric_active_min, day.activeMinutes),
                            tone = GuildBadgeTone.INFO,
                        )
                    }
                    GuildStatusPill(label = guildString(R.string.team_metric_prompts, day.prompts), tone = GuildBadgeTone.NEUTRAL)
                    GuildStatusPill(label = guildString(R.string.team_metric_turns, day.turns), tone = GuildBadgeTone.NEUTRAL)
                    GuildStatusPill(label = guildString(R.string.team_metric_jobs, day.jobs), tone = GuildBadgeTone.NEUTRAL)
                }
            }
        }

        if (state.sharedThreadIds.isNotEmpty()) {
            items(items = state.sharedThreadIds, key = { "thr_$it" }) { tid ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onOpenThread(tid) },
                ) {
                    Text(text = tid, style = GuildTheme.typography.monoSmall, color = colors.brandPrimary)
                }
            }
        }
    }
}
