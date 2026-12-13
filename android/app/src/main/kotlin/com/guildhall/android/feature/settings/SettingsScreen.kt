package com.guildhall.android.feature.settings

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
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.PrecomputedLogView
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildPlural
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.MemberRecord
import com.guildhall.v1.Role
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_SETTINGS_SCREEN = "p17_settings_screen"
const val TEST_TAG_SETTINGS_PRIVACY_CARD = "p17_what_is_recorded_card"
const val TEST_TAG_SETTINGS_CRASH_SWITCH = "p17_crash_reports_switch"
const val TEST_TAG_SETTINGS_SIGNING_CARD = "p17_signing_link_card"
const val TEST_TAG_SETTINGS_MY_DIAGNOSTICS = "p17_my_diagnostics_card"
const val TEST_TAG_SETTINGS_DELETE_ALL_BTN = "p17_delete_all_diagnostics_btn"
const val TEST_TAG_SETTINGS_DELETE_ALL_DIALOG = "p17_delete_all_confirm_dialog"
const val TEST_TAG_SETTINGS_DELETE_ALL_CONFIRM_BTN = "p17_delete_all_confirm_btn"

enum class GuildThemePreference {
    SYSTEM,
    LIGHT,
    DARK,
}

data class SignedInDeviceUiItem(
    val id: String,
    val name: String,
    val platform: String,
    val appVersion: String,
    val isCurrent: Boolean = false,
)

data class MyDiagnosticReportUiItem(
    val id: String,
    val errorCode: String,
    val platform: String,
    val appVersion: String,
    val occurredLabel: String,
    val stackTrace: String = "",
)

data class SettingsUiState(
    val member: MemberRecord? = null,
    val themePreference: GuildThemePreference = GuildThemePreference.SYSTEM,
    val crashPolicy: CrashReportingPolicy = CrashReportingPolicy(),
    val retentionDays: Int = 90,
    val promptRetentionDays: Int = 90,
    val ackedPrivacyVersion: Int = 1,
    val ackedPrivacyDateLabel: String = "",
    val devices: List<SignedInDeviceUiItem> = emptyList(),
    val myDiagnostics: List<MyDiagnosticReportUiItem> = emptyList(),
    val windowsSigningProviderLabel: String = "",
    val nextSigningExpiryLabel: String = "",
)

object SettingsRoleGate {
    /**
     * P17 Signing link card is visible ONLY to release managers, admins, super_admins, and the owner;
     * hidden for developers, builders, and plain members (Dev Plan §14.1, §22 WP-206/WP-213).
     */
    fun canViewSigningCard(member: MemberRecord?): Boolean {
        if (member == null) return false
        if (member.isOwner) return true
        val allowed = setOf(
            Role.ROLE_RELEASE_MANAGER.name,
            Role.ROLE_ADMIN.name,
            Role.ROLE_SUPER_ADMIN.name,
            "release_manager",
            "admin",
            "super_admin",
        )
        return member.roles.any { it.role in allowed }
    }
}

/**
 * Reusable permanent V6 `"What is recorded / never recorded"` card rendered on P17 Settings and P24 Ledger
 * (V6 Q17 / WP-185 / WP-206 / WP-213). ZERO removed v5 Q17 banner!
 */
@Composable
fun WhatIsRecordedPermanentCard(
    promptRetentionDays: Int = 90,
    ackedVersion: Int? = null,
    ackedDateLabel: String? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    GuildCard(modifier = modifier.fillMaxWidth()) {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            GuildStatusPill(
                label = guildString(L10nR.string.privacy__card__title),
                tone = GuildBadgeTone.INFO,
                icon = GuildIcon.PRIVACY,
            )
        }
        Spacer(modifier = Modifier.height(GuildSpacing.S2))
        Text(
            text = guildString(L10nR.string.privacy__notice__recorded),
            style = GuildTheme.typography.label,
            color = colors.textPrimary,
        )
        Text(
            text = guildString(L10nR.string.privacy__notice__item__active_time),
            style = GuildTheme.typography.bodyCompact,
            color = colors.textSecondary,
        )
        Text(
            text = guildString(L10nR.string.privacy__notice__item__prompts, promptRetentionDays.toString()),
            style = GuildTheme.typography.bodyCompact,
            color = colors.textSecondary,
        )
        Text(
            text = guildString(L10nR.string.privacy__notice__item__crash),
            style = GuildTheme.typography.bodyCompact,
            color = colors.textSecondary,
        )
        Spacer(modifier = Modifier.height(GuildSpacing.S2))
        Text(
            text = guildString(L10nR.string.privacy__notice__never),
            style = GuildTheme.typography.label,
            color = colors.textPrimary,
        )
        Text(
            text = guildString(L10nR.string.privacy__notice__never__list),
            style = GuildTheme.typography.bodyCompact,
            color = colors.textSecondary,
        )
        if (ackedVersion != null && ackedVersion > 0 && !ackedDateLabel.isNullOrBlank()) {
            Spacer(modifier = Modifier.height(GuildSpacing.S2))
            Text(
                text = guildString(L10nR.string.privacy__card__read_on, ackedVersion.toString(), ackedDateLabel),
                style = GuildTheme.typography.caption,
                color = colors.textMuted,
            )
        }
    }
}

/**
 * P17 Settings (Dev Plan §14.1, §22 WP-206/WP-213; V6 Q17 / WP-185 / WP-186):
 * - Theme (System / Light / Dark)
 * - Language (`en` / `zh-Hans`)
 * - Signed-in devices list + Sign out device
 * - Privacy & diagnostics: permanent `"What is recorded / never recorded"` card, `"Send crash reports"`
 *   switch (disabled when admin master switch off), `"My diagnostics"` list + view + Delete + `"Delete all"` confirm
 * - Role-gated read-only Signing link card (hidden for developer, opens P19 read-only Signing summary)
 */
@Composable
fun SettingsScreen(
    state: SettingsUiState,
    onSelectTheme: (GuildThemePreference) -> Unit = {},
    onToggleLocale: (GuildLocale) -> Unit = {},
    onRevokeDevice: (String) -> Unit = {},
    onToggleCrashReporting: (Boolean) -> Unit = {},
    onDeleteDiagnostic: (String) -> Unit = {},
    onDeleteAllDiagnostics: () -> Unit = {},
    onOpenSigningOverview: () -> Unit = {},
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current
    var showDeleteAllDialog by remember { mutableStateOf(false) }
    var inspectingReport by remember { mutableStateOf<MyDiagnosticReportUiItem?>(null) }

    if (showDeleteAllDialog) {
        val count = state.myDiagnostics.size
        AlertDialog(
            modifier = Modifier.testTag(TEST_TAG_SETTINGS_DELETE_ALL_DIALOG),
            onDismissRequest = { showDeleteAllDialog = false },
            title = {
                Text(
                    text = guildString(L10nR.string.diagnostics__mine__delete_all),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            },
            text = {
                Text(
                    text = guildPlural(L10nR.plurals.diagnostics__mine__delete_all__confirm, count, count),
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
            },
            confirmButton = {
                Button(
                    onClick = {
                        showDeleteAllDialog = false
                        onDeleteAllDiagnostics()
                    },
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.testTag(TEST_TAG_SETTINGS_DELETE_ALL_CONFIRM_BTN),
                ) {
                    Text(guildString(L10nR.string.diagnostics__mine__delete_all), style = GuildTheme.typography.label)
                }
            },
            dismissButton = {
                TextButton(onClick = { showDeleteAllDialog = false }) {
                    Text(guildString(L10nR.string.common__cancel), style = GuildTheme.typography.label)
                }
            },
        )
    }

    val selectedDiag = inspectingReport
    if (selectedDiag != null) {
        AlertDialog(
            onDismissRequest = { inspectingReport = null },
            title = {
                Text(
                    text = "${guildString(R.string.settings_diag_stack_title)} · ${selectedDiag.errorCode}",
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            },
            text = {
                PrecomputedLogView(
                    logId = "diag_${selectedDiag.id}",
                    logText = selectedDiag.stackTrace.ifBlank { selectedDiag.errorCode },
                )
            },
            confirmButton = {
                TextButton(onClick = { inspectingReport = null }) {
                    Text(guildString(L10nR.string.common__close), style = GuildTheme.typography.label)
                }
            },
        )
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_SETTINGS_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p17_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Appearance Theme
        item(key = "p17_theme") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(L10nR.string.settings__theme__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    listOf(
                        GuildThemePreference.SYSTEM to L10nR.string.settings__theme__system,
                        GuildThemePreference.LIGHT to L10nR.string.settings__theme__light,
                        GuildThemePreference.DARK to L10nR.string.settings__theme__dark,
                    ).forEach { (pref, resId) ->
                        OutlinedButton(
                            onClick = { onSelectTheme(pref) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(resId),
                                style = GuildTheme.typography.label,
                                color = if (state.themePreference == pref) colors.brandPrimary else colors.textSecondary,
                            )
                        }
                    }
                }
            }
        }

        // Language (en / zh-Hans strictly)
        item(key = "p17_language") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(L10nR.string.settings__language__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    OutlinedButton(
                        onClick = { onToggleLocale(GuildLocale.EN) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.settings__language__en),
                            style = GuildTheme.typography.label,
                            color = if (locale == GuildLocale.EN) colors.brandPrimary else colors.textSecondary,
                        )
                    }
                    OutlinedButton(
                        onClick = { onToggleLocale(GuildLocale.ZH_HANS) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.settings__language__zh_hans),
                            style = GuildTheme.typography.label,
                            color = if (locale == GuildLocale.ZH_HANS) colors.brandPrimary else colors.textSecondary,
                        )
                    }
                }
            }
        }

        // Permanent "What is recorded / never recorded" card (WP-185 / V6 Q17)
        item(key = "p17_what_is_recorded") {
            WhatIsRecordedPermanentCard(
                promptRetentionDays = state.promptRetentionDays,
                ackedVersion = state.ackedPrivacyVersion,
                ackedDateLabel = state.ackedPrivacyDateLabel,
                modifier = Modifier.testTag(TEST_TAG_SETTINGS_PRIVACY_CARD),
            )
        }

        // Privacy & diagnostics: Send crash reports switch + My diagnostics list + Delete + Delete all
        item(key = "p17_privacy_diagnostics") {
            GuildCard(modifier = Modifier.testTag(TEST_TAG_SETTINGS_MY_DIAGNOSTICS).fillMaxWidth()) {
                Text(
                    text = guildString(L10nR.string.settings__privacy__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(L10nR.string.diagnostics__crash_reports),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                        modifier = Modifier.weight(1f),
                    )
                    Switch(
                        checked = state.crashPolicy.memberEnabled && state.crashPolicy.adminEnabled,
                        enabled = state.crashPolicy.adminEnabled,
                        onCheckedChange = onToggleCrashReporting,
                        modifier = Modifier.testTag(TEST_TAG_SETTINGS_CRASH_SWITCH),
                    )
                }
                if (!state.crashPolicy.adminEnabled) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(L10nR.string.diagnostics__crash__admin_off),
                        style = GuildTheme.typography.caption,
                        color = colors.textMuted,
                    )
                } else if (!state.crashPolicy.memberEnabled) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(L10nR.string.diagnostics__crash__off_note, state.retentionDays.toString()),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                }

                HorizontalDivider(modifier = Modifier.padding(vertical = GuildSpacing.S3), color = colors.borderSubtle)

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(L10nR.string.diagnostics__mine__title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    if (state.myDiagnostics.isNotEmpty()) {
                        TextButton(
                            onClick = { showDeleteAllDialog = true },
                            modifier = Modifier
                                .testTag(TEST_TAG_SETTINGS_DELETE_ALL_BTN)
                                .heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(L10nR.string.diagnostics__mine__delete_all),
                                style = GuildTheme.typography.label,
                                color = colors.statusCritical,
                            )
                        }
                    }
                }
                Text(
                    text = guildString(L10nR.string.diagnostics__mine__retention, state.retentionDays.toString()),
                    style = GuildTheme.typography.caption,
                    color = colors.textMuted,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                if (state.myDiagnostics.isEmpty()) {
                    Text(
                        text = guildString(L10nR.string.diagnostics__mine__empty),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                } else {
                    Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                        for (report in state.myDiagnostics) {
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                horizontalArrangement = Arrangement.SpaceBetween,
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(modifier = Modifier.weight(1f)) {
                                    Text(
                                        text = "${report.errorCode} · ${report.appVersion}",
                                        style = GuildTheme.typography.bodyCompact,
                                        color = colors.textPrimary,
                                    )
                                    Text(
                                        text = "${report.platform} · ${report.occurredLabel}",
                                        style = GuildTheme.typography.caption,
                                        color = colors.textMuted,
                                    )
                                }
                                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                                    TextButton(
                                        onClick = { inspectingReport = report },
                                        modifier = Modifier.heightIn(min = 48.dp),
                                    ) {
                                        Text(guildString(L10nR.string.common__open), style = GuildTheme.typography.label)
                                    }
                                    TextButton(
                                        onClick = { onDeleteDiagnostic(report.id) },
                                        modifier = Modifier.heightIn(min = 48.dp),
                                    ) {
                                        Text(
                                            text = guildString(L10nR.string.diagnostics__mine__delete),
                                            style = GuildTheme.typography.label,
                                            color = colors.statusCritical,
                                        )
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }

        // Role-gated Signing link card (HIDDEN for developer/member, VISIBLE for release_manager/admin/super_admin/owner!)
        if (SettingsRoleGate.canViewSigningCard(state.member)) {
            item(key = "p17_signing_link") {
                GuildCard(modifier = Modifier.testTag(TEST_TAG_SETTINGS_SIGNING_CARD).fillMaxWidth()) {
                    Text(
                        text = guildString(L10nR.string.settings__signing__card_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(R.string.settings_signing_summary),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                    if (state.windowsSigningProviderLabel.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(
                            text = guildString(L10nR.string.settings__signing__windows_provider, state.windowsSigningProviderLabel),
                            style = GuildTheme.typography.caption,
                            color = colors.textSecondary,
                        )
                    }
                    if (state.nextSigningExpiryLabel.isNotBlank()) {
                        Text(
                            text = state.nextSigningExpiryLabel,
                            style = GuildTheme.typography.caption,
                            color = colors.textSecondary,
                        )
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    OutlinedButton(
                        onClick = onOpenSigningOverview,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(L10nR.string.settings__signing__open), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        // Signed-in devices
        if (state.devices.isNotEmpty()) {
            item(key = "p17_devices_header") {
                Text(
                    text = guildString(L10nR.string.settings__devices__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.devices, key = { "dev_${it.id}" }) { dev ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f)) {
                            Text(text = dev.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                            Text(text = "${dev.platform} · ${dev.appVersion}", style = GuildTheme.typography.caption, color = colors.textSecondary)
                        }
                        if (dev.isCurrent) {
                            GuildStatusPill(
                                label = guildString(R.string.settings_current_device),
                                tone = GuildBadgeTone.SUCCESS,
                                icon = GuildIcon.CHECK_CIRCLE,
                            )
                        } else {
                            OutlinedButton(
                                onClick = { onRevokeDevice(dev.id) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = guildString(L10nR.string.settings__devices__revoke),
                                    style = GuildTheme.typography.label,
                                    color = colors.statusCritical,
                                )
                            }
                        }
                    }
                }
            }
        }
    }
}
