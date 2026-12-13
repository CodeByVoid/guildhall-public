package com.guildhall.android.ui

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
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.data.stores.SetupReadOnlyState
import com.guildhall.core.data.stores.SetupStepRecord
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.v1.SetupStepStatus
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_SETUP_READONLY = "setup_readonly_screen"
const val TEST_TAG_SETUP_STEP_PREFIX = "setup_step_"

/**
 * P28 First-run setup (read-only on Android, Dev Plan §7.18, §14.1, WP-210 step 5):
 * - Displays `"Setup runs on a Mac or Windows computer"` / `"初始设置需在 Mac 或 Windows 电脑上进行"`.
 * - Lists every setup step and its current read-only status without any mutating/configuration controls.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SetupReadOnlyScreen(
    state: SetupReadOnlyState,
    onRefresh: () -> Unit,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    Scaffold(
        modifier = modifier
            .testTag(TEST_TAG_SETUP_READONLY)
            .fillMaxSize(),
        containerColor = colors.surfaceCanvas,
        topBar = {
            TopAppBar(
                title = {
                    Text(
                        text = guildString(L10nR.string.page__p28__title),
                        style = GuildTheme.typography.title,
                        color = colors.textPrimary,
                    )
                },
                navigationIcon = {
                    if (onBack != null) {
                        TextButton(
                            onClick = onBack,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(L10nR.string.common__back),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }
                },
                actions = {
                    TextButton(
                        onClick = onRefresh,
                        enabled = !state.isLoading,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.common__refresh),
                            style = GuildTheme.typography.label,
                        )
                    }
                },
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = colors.surfacePrimary,
                ),
            )
        },
    ) { innerPadding ->
        LazyColumn(
            modifier = Modifier
                .fillMaxSize()
                .padding(innerPadding),
            contentPadding = PaddingValues(GuildSpacing.S4),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
        ) {
            item(key = "desktop_only_banner") {
                DesktopOnlyBanner(
                    title = guildString(L10nR.string.setup__desktop_only),
                    subtitle = guildString(R.string.setup_read_only_hint),
                )
            }

            val err = state.errorMessage
            if (!err.isNullOrBlank()) {
                item(key = "setup_error") {
                    GuildStatusPill(
                        label = err,
                        tone = GuildBadgeTone.CRITICAL,
                        icon = GuildIcon.ALERT_CRITICAL,
                    )
                }
            }

            items(items = state.steps, key = { it.key }) { step ->
                SetupStepReadOnlyRow(step = step)
            }
        }
    }
}

@Composable
private fun SetupStepReadOnlyRow(step: SetupStepRecord) {
    val colors = GuildTheme.colors
    val (statusLabel, tone, icon) = resolveSetupStepStatus(step.status)

    GuildCard(
        modifier = Modifier
            .testTag("$TEST_TAG_SETUP_STEP_PREFIX${step.key}")
            .fillMaxWidth(),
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
                    text = guildString(R.string.setup_step_number, step.index),
                    style = GuildTheme.typography.caption,
                    color = colors.textMuted,
                )
                Text(
                    text = resolveSetupStepTitle(step.key),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                if (step.completedByName.isNotBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(R.string.setup_completed_by, step.completedByName),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                }
            }
            GuildStatusPill(
                label = statusLabel,
                tone = tone,
                icon = icon,
            )
        }
    }
}

@Composable
private fun resolveSetupStepTitle(key: String): String = when (key) {
    "organization" -> guildString(L10nR.string.setup__step__organization)
    "hub_profile" -> guildString(L10nR.string.setup__step__hub_profile)
    "provider_accounts" -> guildString(L10nR.string.setup__step__providers)
    "toolchains" -> guildString(L10nR.string.setup__step__toolchains)
    "cleanup_policy" -> guildString(L10nR.string.setup__step__cleanup)
    "roles_on_duty" -> guildString(L10nR.string.setup__step__roles)
    "build_node" -> guildString(L10nR.string.setup__step__build_node)
    "archive_remote" -> guildString(L10nR.string.setup__step__archive)
    "backup_target" -> guildString(L10nR.string.setup__step__backup)
    "developer_accounts" -> guildString(L10nR.string.setup__step__dev_accounts)
    "ups" -> guildString(L10nR.string.setup__step__ups)
    "privacy_diagnostics" -> guildString(L10nR.string.setup__step__privacy)
    "budgets" -> guildString(L10nR.string.setup__step__budgets)
    else -> key
}

@Composable
private fun resolveSetupStepStatus(status: SetupStepStatus): Triple<String, GuildBadgeTone, GuildIcon> = when (status) {
    SetupStepStatus.SETUP_STEP_STATUS_DONE -> Triple(
        guildString(L10nR.string.setup__state__passed),
        GuildBadgeTone.SUCCESS,
        GuildIcon.CHECK_CIRCLE,
    )
    SetupStepStatus.SETUP_STEP_STATUS_SKIPPED -> Triple(
        guildString(L10nR.string.setup__state__skipped),
        GuildBadgeTone.NEUTRAL,
        GuildIcon.ALERT_INFO,
    )
    SetupStepStatus.SETUP_STEP_STATUS_FAILED -> Triple(
        guildString(L10nR.string.setup__state__failed),
        GuildBadgeTone.CRITICAL,
        GuildIcon.ALERT_CRITICAL,
    )
    else -> Triple(
        guildString(L10nR.string.setup__state__not_started),
        GuildBadgeTone.NEUTRAL,
        GuildIcon.CLOCK_ETA,
    )
}
