package com.guildhall.android.feature.reports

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
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedTextField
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
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.android.feature.settings.WhatIsRecordedPermanentCard
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.DailyLogEntryRecord
import com.guildhall.v1.ReportState
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_MORNING_BRIEF_SCREEN = "p23_morning_brief_screen"
const val TEST_TAG_USAGE_LEDGER_SCREEN = "p24_usage_ledger_screen"
const val TEST_TAG_LEDGER_PRIVACY_CARD = "p24_what_is_recorded_card"
const val TEST_TAG_LEDGER_ACTIVE_TIME_SECTION = "p24_active_time_section"
const val TEST_TAG_DAILY_LOG_SCREEN = "p25_daily_log_screen"

// ---------- P23 Morning brief ----------

data class MorningBriefUiState(
    val date: String,
    val reportState: String = ReportState.REPORT_STATE_READY.name,
    val bodyMarkdown: String = "",
    val runId: String = "",
)

/**
 * P23 Morning brief (Dev Plan §14.1, §22 WP-213/WP-220):
 * - Feishu brief deep-link target (`guildhall://brief/<date>`)
 * - Missed brief banner with `"Run now"` (`GenerateNow`) action
 */
@Composable
fun MorningBriefScreen(
    state: MorningBriefUiState,
    onRunNow: (date: String) -> Unit = {},
    onOpenRun: (runId: String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val isMissed = state.reportState == ReportState.REPORT_STATE_MISSED.name

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_MORNING_BRIEF_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p23_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p23_header") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(L10nR.string.brief__date, state.date.ifBlank { "Today" }),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                if (isMissed) {
                    GuildStatusPill(
                        label = guildString(R.string.brief_missed_banner),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.ALERT_WARNING,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Button(
                        onClick = { onRunNow(state.date) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(R.string.brief_run_now), style = GuildTheme.typography.label)
                    }
                } else if (state.bodyMarkdown.isBlank()) {
                    GuildEmptyState(
                        message = guildString(L10nR.string.brief__empty, state.date),
                        icon = GuildIcon.BRIEF,
                    )
                } else {
                    Text(
                        text = state.bodyMarkdown,
                        style = GuildTheme.typography.body,
                        color = colors.textPrimary,
                    )
                    if (state.runId.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        TextButton(onClick = { onOpenRun(state.runId) }, modifier = Modifier.heightIn(min = 48.dp)) {
                            Text(text = state.runId, style = GuildTheme.typography.monoSmall)
                        }
                    }
                }
            }
        }
    }
}

// ---------- P24 Usage & activity ledger ----------

data class LedgerDayUiItem(
    val date: String,
    val activeMinutes: Int,
    val prompts: Int,
    val turns: Int,
    val tokensIn: Long,
    val tokensOut: Long,
    val costMicro: Long,
)

data class UsageLedgerUiState(
    val activeTimeEnabled: Boolean = true, // V6 Q17: ON by default!
    val myDays: List<LedgerDayUiItem> = emptyList(),
    val teamTotalCostMicro: Long = 0L,
    val memberBudgetCapMicro: Long? = null, // null = Unlimited (R50: ZERO warnings/banners!)
    val projectBudgetCapMicro: Long? = null, // null = Unlimited
    val fairUseApplies: Boolean = false,
    val fairUseText: String = "",
    val promptRetentionDays: Int = 90,
)

/**
 * P24 Usage & activity ledger (Dev Plan §14.1, §22 WP-206/WP-213/WP-220; V6 Q17 / WP-185):
 * - Active time shown ON by default; replaced by `"Active time is not recorded on this hub"` /
 *   `"本中枢未记录活跃时间"` ONLY when turned off (`activeTimeEnabled == false`).
 * - Permanent `"What is recorded / never recorded"` card; ZERO removed v5 Q17 banner!
 * - `"Unlimited"` budgets when caps are null; ZERO `budget.warn*`/`budget.banner*`/`budget.wait*` strings!
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun UsageLedgerScreen(
    state: UsageLedgerUiState,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var teamView by rememberSaveable { mutableStateOf(false) }
    val totalActiveMinutes = state.myDays.sumOf { it.activeMinutes }
    val totalCostMicro = state.myDays.sumOf { it.costMicro }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_USAGE_LEDGER_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p24_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Permanent V6 "What is recorded / never recorded" card (NO removed v5 Q17 banner!)
        item(key = "p24_privacy_card") {
            WhatIsRecordedPermanentCard(
                promptRetentionDays = state.promptRetentionDays,
                modifier = Modifier.testTag(TEST_TAG_LEDGER_PRIVACY_CARD),
            )
        }

        // View switch: My activity / Team overview
        item(key = "p24_view_switch") {
            Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                FilterChip(
                    selected = !teamView,
                    onClick = { teamView = false },
                    label = { Text(guildString(L10nR.string.ledger__my_view)) },
                )
                FilterChip(
                    selected = teamView,
                    onClick = { teamView = true },
                    label = { Text(guildString(L10nR.string.ledger__team_view)) },
                )
            }
        }

        // Active-time card: ON by default; replaced by exact message ONLY when turned off
        item(key = "p24_active_time") {
            GuildCard(modifier = Modifier.testTag(TEST_TAG_LEDGER_ACTIVE_TIME_SECTION).fillMaxWidth()) {
                Text(
                    text = guildString(L10nR.string.ledger__active_time),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                if (state.activeTimeEnabled) {
                    GuildStatusPill(
                        label = guildString(R.string.team_metric_active_min, totalActiveMinutes),
                        tone = GuildBadgeTone.INFO,
                        icon = GuildIcon.CLOCK_ETA,
                    )
                } else {
                    Text(
                        text = guildString(R.string.active_time_not_recorded),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        }

        // Spend & Unlimited Budgets (R50: null -> Unlimited, zero warn/banner/wait strings!)
        item(key = "p24_spend_budgets") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(
                        L10nR.string.ledger__spend_this_month,
                        V6BuildQueuePresentation.formatMicroUsd(if (teamView) state.teamTotalCostMicro else totalCostMicro),
                    ),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Text(
                    text = guildString(R.string.ledger_budget_section),
                    style = GuildTheme.typography.label,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    val memberBudgetText = state.memberBudgetCapMicro?.let(V6BuildQueuePresentation::formatMicroUsd)
                        ?: guildString(L10nR.string.budget__unlimited)
                    val projectBudgetText = state.projectBudgetCapMicro?.let(V6BuildQueuePresentation::formatMicroUsd)
                        ?: guildString(L10nR.string.budget__unlimited)
                    GuildStatusPill(
                        label = "${guildString(L10nR.string.budget__scope__member)}: $memberBudgetText",
                        tone = GuildBadgeTone.NEUTRAL,
                    )
                    GuildStatusPill(
                        label = "${guildString(L10nR.string.budget__scope__project)}: $projectBudgetText",
                        tone = GuildBadgeTone.NEUTRAL,
                    )
                }
            }
        }

        if (state.fairUseApplies && state.fairUseText.isNotBlank()) {
            item(key = "p24_fair_use") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(
                        text = guildString(R.string.ledger_fair_use_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(text = state.fairUseText, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                }
            }
        }

        // Daily ledger rows
        items(items = state.myDays, key = { "ld_${it.date}" }) { day ->
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(text = day.date, style = GuildTheme.typography.headline, color = colors.textPrimary)
                    Text(
                        text = V6BuildQueuePresentation.formatMicroUsd(day.costMicro),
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
                }
            }
        }
    }
}

// ---------- P25 Daily log & updates ----------

data class PrTestReportUiItem(
    val id: String,
    val prLabel: String,
    val passed: Boolean,
    val summary: String,
)

data class DailyLogUiState(
    val date: String,
    val projectName: String = "",
    val draftReportId: String = "",
    val draftMarkdown: String = "",
    val draftConfirmed: Boolean = false,
    val prTestReports: List<PrTestReportUiItem> = emptyList(),
    val entries: List<DailyLogEntryRecord> = emptyList(),
)

/**
 * P25 Daily log & updates (Dev Plan §14.1, §22 WP-213/WP-220):
 * - 08:05 daily update draft view, edit, and confirm (`ConfirmDailyUpdate`)
 * - P3 PR test reports section
 * - Project daily log entries (`commit`, `pr`, `build`, `decision`, `stage`, `note`)
 */
@Composable
fun DailyLogAndUpdatesScreen(
    state: DailyLogUiState,
    onConfirmDailyUpdate: (reportId: String, editedBody: String) -> Unit = { _, _ -> },
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var draftText by rememberSaveable(state.draftReportId, state.draftMarkdown) { mutableStateOf(state.draftMarkdown) }
    var confirmedLocal by rememberSaveable(state.draftReportId, state.draftConfirmed) { mutableStateOf(state.draftConfirmed) }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_DAILY_LOG_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p25_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // 08:05 Daily update draft / edit / confirm card
        item(key = "p25_daily_update_draft") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(R.string.daily_update_draft_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    if (confirmedLocal) {
                        GuildStatusPill(
                            label = guildString(R.string.daily_update_confirmed_badge),
                            tone = GuildBadgeTone.SUCCESS,
                            icon = GuildIcon.CHECK_CIRCLE,
                        )
                    }
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                OutlinedTextField(
                    value = draftText,
                    onValueChange = { draftText = it },
                    enabled = !confirmedLocal,
                    modifier = Modifier.fillMaxWidth(),
                    minLines = 3,
                )
                if (!confirmedLocal) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Button(
                        onClick = {
                            onConfirmDailyUpdate(state.draftReportId, draftText)
                            confirmedLocal = true
                        },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(R.string.daily_update_confirm), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        // P3 PR test reports
        if (state.prTestReports.isNotEmpty()) {
            item(key = "p25_pr_reports_header") {
                Text(
                    text = guildString(R.string.daily_log_pr_reports_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.prTestReports, key = { "prrep_${it.id}" }) { pr ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(text = pr.prLabel, style = GuildTheme.typography.headline, color = colors.textPrimary)
                        GuildStatusPill(
                            label = if (pr.passed) guildString(L10nR.string.admin__test__passed) else guildString(L10nR.string.runs__history__filter__failed),
                            tone = if (pr.passed) GuildBadgeTone.SUCCESS else GuildBadgeTone.CRITICAL,
                            icon = if (pr.passed) GuildIcon.CHECK_CIRCLE else GuildIcon.ALERT_CRITICAL,
                        )
                    }
                    if (pr.summary.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(text = pr.summary, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                    }
                }
            }
        }

        // Project daily log entries
        item(key = "p25_entries_header") {
            Text(
                text = guildString(R.string.daily_log_entries_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        }
        if (state.entries.isEmpty()) {
            item(key = "p25_entries_empty") {
                GuildEmptyState(
                    message = guildString(L10nR.string.dailylog__empty, state.date),
                    icon = GuildIcon.BRIEF,
                )
            }
        } else {
            items(items = state.entries, key = { "dle_${it.id}" }) { entry ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        GuildStatusPill(label = entry.kind, tone = GuildBadgeTone.INFO)
                        if (entry.ref.isNotBlank()) {
                            Text(text = entry.ref, style = GuildTheme.typography.monoSmall, color = colors.textMuted)
                        }
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(text = entry.body, style = GuildTheme.typography.bodyCompact, color = colors.textPrimary)
                }
            }
        }
    }
}
