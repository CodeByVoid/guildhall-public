package com.guildhall.android.feature.phase3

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
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.v1.AutomationState
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_AUTOMATIONS_SCREEN = "p10_automations_screen"
const val TEST_TAG_AUTOMATION_BUILDER_SCREEN = "p11_automation_builder_screen"

data class AutomationUiItem(
    val id: String,
    val name: String,
    val ownerName: String,
    val state: String,
    val triggerSummary: String,
    val autonomyLevel: String = "L1", // L0, L1, L2
    val budgetCapMicro: Long? = null, // null = Unlimited (R50)
)

data class AutomationsUiState(
    val automations: List<AutomationUiItem> = emptyList(),
)

data class AutomationBuilderRunUiItem(
    val id: String,
    val state: String,
    val summary: String,
    val startedLabel: String,
)

data class AutomationBuilderUiState(
    val automation: AutomationUiItem,
    val promptTemplate: String = "",
    val triggers: List<String> = emptyList(),
    val steps: List<String> = emptyList(),
    val recentRuns: List<AutomationBuilderRunUiItem> = emptyList(),
)

/**
 * P10 Automations (Dev Plan §14.1, §22 WP-308):
 * - Displays list of automations with state, owner, trigger, autonomy L0–L2, and Unlimited budget
 *   (zero budget warnings when cap is null, R50).
 * - Pause/Resume actions and click-through to P11 read-only Automation builder.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AutomationsScreen(
    state: AutomationsUiState,
    onOpenAutomation: (String) -> Unit = {},
    onTogglePause: (automationId: String, pause: Boolean) -> Unit = { _, _ -> },
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_AUTOMATIONS_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p10_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        if (state.automations.isEmpty()) {
            item(key = "p10_empty") {
                GuildEmptyState(
                    message = guildString(L10nR.string.automations__empty),
                    icon = GuildIcon.AUTOMATION,
                )
            }
        } else {
            items(items = state.automations, key = { "auto_${it.id}" }) { auto ->
                val isPaused = auto.state == AutomationState.AUTOMATION_STATE_PAUSED.name ||
                    auto.state.equals("paused", ignoreCase = true)
                val isActive = auto.state == AutomationState.AUTOMATION_STATE_ACTIVE.name ||
                    auto.state.equals("active", ignoreCase = true)

                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onOpenAutomation(auto.id) },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = auto.name,
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                        )
                        GuildStatusPill(
                            label = automationStateLabel(auto.state),
                            tone = if (isActive) GuildBadgeTone.SUCCESS else if (isPaused) GuildBadgeTone.WARNING else GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.AUTOMATION,
                        )
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(R.string.auto_owner_label, auto.ownerName),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    Text(
                        text = guildString(R.string.auto_trigger_label, auto.triggerSummary),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                    ) {
                        GuildStatusPill(
                            label = autonomyLabel(auto.autonomyLevel),
                            tone = GuildBadgeTone.INFO,
                        )
                        GuildStatusPill(
                            label = auto.budgetCapMicro?.let(V6BuildQueuePresentation::formatMicroUsd)
                                ?: guildString(L10nR.string.budget__unlimited),
                            tone = GuildBadgeTone.NEUTRAL,
                        )
                    }
                    if (isActive || isPaused) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        OutlinedButton(
                            onClick = { onTogglePause(auto.id, !isPaused) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = if (isPaused) guildString(R.string.auto_resume_btn) else guildString(R.string.auto_pause_btn),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }
                }
            }
        }
    }
}

/**
 * P11 Automation builder (Read-only on Android per Dev Plan §14.1, §22 WP-308):
 * - Read-only triggers, prompt template, steps, recent runs history
 * - `"Continue on desktop"` / `"请在桌面端继续"` banner
 */
@Composable
fun AutomationBuilderReadOnlyScreen(
    state: AutomationBuilderUiState,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_AUTOMATION_BUILDER_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p11_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p11_desktop_banner") {
            DesktopOnlyBanner(
                title = guildString(L10nR.string.admin__continue_on_desktop),
                subtitle = guildString(R.string.auto_builder_readonly_hint),
            )
        }

        item(key = "p11_summary") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(text = state.automation.name, style = GuildTheme.typography.title, color = colors.textPrimary)
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    GuildStatusPill(label = autonomyLabel(state.automation.autonomyLevel), tone = GuildBadgeTone.INFO)
                    GuildStatusPill(
                        label = state.automation.budgetCapMicro?.let(V6BuildQueuePresentation::formatMicroUsd)
                            ?: guildString(L10nR.string.budget__unlimited),
                        tone = GuildBadgeTone.NEUTRAL,
                    )
                }
            }
        }

        item(key = "p11_triggers") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(R.string.auto_builder_triggers),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                val list = state.triggers.ifEmpty { listOf(state.automation.triggerSummary) }
                for (tr in list) {
                    Text(text = "• $tr", style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                }
            }
        }

        if (state.promptTemplate.isNotBlank()) {
            item(key = "p11_prompt") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(
                        text = guildString(L10nR.string.automation_builder__prompt),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(text = state.promptTemplate, style = GuildTheme.typography.monoSmall, color = colors.textSecondary)
                }
            }
        }

        item(key = "p11_steps") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(R.string.auto_builder_steps),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                state.steps.forEachIndexed { idx, step ->
                    Text(
                        text = "${idx + 1}. $step",
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                }
            }
        }

        if (state.recentRuns.isNotEmpty()) {
            item(key = "p11_runs_header") {
                Text(
                    text = guildString(R.string.auto_builder_runs),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.recentRuns, key = { "arun_${it.id}" }) { run ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(text = run.summary.ifBlank { run.id }, style = GuildTheme.typography.bodyCompact, color = colors.textPrimary)
                        GuildStatusPill(label = run.state, tone = GuildBadgeTone.NEUTRAL)
                    }
                    Text(text = run.startedLabel, style = GuildTheme.typography.caption, color = colors.textMuted)
                }
            }
        }
    }
}

@Composable
private fun automationStateLabel(state: String): String = when {
    state == AutomationState.AUTOMATION_STATE_ACTIVE.name || state.equals("active", true) ->
        guildString(R.string.auto_state_active)
    state == AutomationState.AUTOMATION_STATE_PAUSED.name || state.equals("paused", true) ->
        guildString(R.string.auto_state_paused)
    state == AutomationState.AUTOMATION_STATE_AWAITING_APPROVAL.name || state.equals("awaiting_approval", true) ->
        guildString(R.string.auto_state_awaiting)
    else -> guildString(R.string.auto_state_draft)
}

@Composable
private fun autonomyLabel(level: String): String = when (level.uppercase()) {
    "L0" -> guildString(L10nR.string.automations__level__l0)
    "L1" -> guildString(L10nR.string.automations__level__l1)
    "L2" -> guildString(L10nR.string.automations__level__l2)
    "L3" -> guildString(L10nR.string.automations__level__l3)
    else -> level
}
