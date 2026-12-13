package com.guildhall.android.feature.inbox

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
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.NotificationRecord
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.v1.NotificationState
import java.time.Instant
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_NOTIFICATIONS_SCREEN = "p30_notifications_screen"
const val TEST_TAG_FOCUS_BANNER = "p30_focus_banner"

data class NotificationPrefUiItem(
    val kind: String,
    val label: String,
    val push: Boolean = true,
    val feishu: Boolean = true,
    val inApp: Boolean = true,
)

data class NotificationsUiState(
    val focusUntilMs: Long? = null,
    val preferences: List<NotificationPrefUiItem> = emptyList(),
    val notifications: List<NotificationRecord> = emptyList(),
    val nowMs: Long = System.currentTimeMillis(),
)

enum class FocusHoldPreset {
    MIN_30,
    HOUR_1,
    HOUR_2,
    TOMORROW,
    CLEAR,
}

object FocusHoldCalculator {
    fun computeFocusUntilMs(preset: FocusHoldPreset, nowMs: Long, zoneId: ZoneId = ZoneId.systemDefault()): Long {
        return when (preset) {
            FocusHoldPreset.MIN_30 -> nowMs + 30L * 60_000L
            FocusHoldPreset.HOUR_1 -> nowMs + 60L * 60_000L
            FocusHoldPreset.HOUR_2 -> nowMs + 120L * 60_000L
            FocusHoldPreset.TOMORROW -> {
                val zdt = Instant.ofEpochMilli(nowMs).atZone(zoneId)
                zdt.toLocalDate().plusDays(1).atTime(9, 0).atZone(zoneId).toInstant().toEpochMilli()
            }
            FocusHoldPreset.CLEAR -> 0L
        }
    }

    fun isCriticalP0Notification(notif: NotificationRecord): Boolean =
        notif.kind.equals("alert_critical", ignoreCase = true) ||
            notif.kind.equals("p0_alert", ignoreCase = true) ||
            notif.params["severity"].equals("critical", ignoreCase = true)

    fun isSuppressedByFocus(notif: NotificationRecord, focusUntilMs: Long?, nowMs: Long): Boolean {
        val active = focusUntilMs != null && focusUntilMs > nowMs
        if (!active) return false
        return !isCriticalP0Notification(notif)
    }
}

/**
 * P30 Notifications (Dev Plan §14.1, §22 WP-212):
 * - Focus Hold (`focus_until`: 30m / 1h / 2h / tomorrow / clear) suppressing non-critical notifications
 *   while allowing P0 critical alerts through!
 * - Notification preferences (`push`, `feishu`, `in_app`)
 * - Notification history with Mark read & Mark all read
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun NotificationsScreen(
    state: NotificationsUiState,
    onSetFocusHold: (focusUntilMs: Long) -> Unit = {},
    onTogglePreference: (kind: String, channel: String, enabled: Boolean) -> Unit = { _, _, _ -> },
    onMarkRead: (String) -> Unit = {},
    onMarkAllRead: () -> Unit = {},
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit = {},
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current
    val activeFocusUntil = state.focusUntilMs?.takeIf { it > state.nowMs }
    val focusActive = activeFocusUntil != null

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_NOTIFICATIONS_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p30_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Focus Hold card
        item(key = "p30_focus") {
            GuildCard(modifier = Modifier.testTag(TEST_TAG_FOCUS_BANNER).fillMaxWidth()) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(R.string.notif_focus_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    GuildStatusPill(
                        label = if (activeFocusUntil != null) {
                            GuildFormatters.formatClockTime(activeFocusUntil, locale, use24Hour = true, zoneId = zoneId)
                        } else {
                            guildString(L10nR.string.common__none)
                        },
                        tone = if (focusActive) GuildBadgeTone.WARNING else GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.BELL,
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Text(
                    text = if (activeFocusUntil != null) {
                        val untilClock = GuildFormatters.formatClockTime(activeFocusUntil, locale, use24Hour = true, zoneId = zoneId)
                        guildString(R.string.notif_focus_active, untilClock)
                    } else {
                        guildString(R.string.notif_focus_inactive)
                    },
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    OutlinedButton(
                        onClick = { onSetFocusHold(FocusHoldCalculator.computeFocusUntilMs(FocusHoldPreset.MIN_30, state.nowMs, zoneId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(guildString(R.string.notif_focus_30m), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onSetFocusHold(FocusHoldCalculator.computeFocusUntilMs(FocusHoldPreset.HOUR_1, state.nowMs, zoneId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(guildString(R.string.notif_focus_1h), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onSetFocusHold(FocusHoldCalculator.computeFocusUntilMs(FocusHoldPreset.HOUR_2, state.nowMs, zoneId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(guildString(R.string.notif_focus_2h), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onSetFocusHold(FocusHoldCalculator.computeFocusUntilMs(FocusHoldPreset.TOMORROW, state.nowMs, zoneId)) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(guildString(R.string.notif_focus_tomorrow), style = GuildTheme.typography.label)
                    }
                    if (focusActive) {
                        OutlinedButton(
                            onClick = { onSetFocusHold(0L) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(R.string.notif_focus_clear),
                                style = GuildTheme.typography.label,
                                color = colors.statusCritical,
                            )
                        }
                    }
                }
            }
        }

        // Preferences
        if (state.preferences.isNotEmpty()) {
            item(key = "p30_prefs_header") {
                Text(
                    text = guildString(R.string.notif_prefs_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.preferences, key = { "pref_${it.kind}" }) { pref ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Text(text = pref.label, style = GuildTheme.typography.headline, color = colors.textPrimary)
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        PreferenceToggle(
                            label = guildString(R.string.notif_channel_push),
                            checked = pref.push,
                            onCheckedChange = { onTogglePreference(pref.kind, "push", it) },
                        )
                        PreferenceToggle(
                            label = guildString(R.string.notif_channel_feishu),
                            checked = pref.feishu,
                            onCheckedChange = { onTogglePreference(pref.kind, "feishu", it) },
                        )
                        PreferenceToggle(
                            label = guildString(R.string.notif_channel_in_app),
                            checked = pref.inApp,
                            onCheckedChange = { onTogglePreference(pref.kind, "in_app", it) },
                        )
                    }
                }
            }
        }

        // History header
        item(key = "p30_history_header") {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = guildString(R.string.notif_history_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                if (state.notifications.isNotEmpty()) {
                    TextButton(onClick = onMarkAllRead, modifier = Modifier.heightIn(min = 48.dp)) {
                        Text(text = guildString(L10nR.string.notifications__mark_all_read), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        if (state.notifications.isEmpty()) {
            item(key = "p30_empty") {
                GuildEmptyState(message = guildString(L10nR.string.notifications__empty), icon = GuildIcon.BELL)
            }
        } else {
            items(items = state.notifications, key = { "hist_${it.id}" }) { notif ->
                val isCritical = FocusHoldCalculator.isCriticalP0Notification(notif)
                val suppressed = FocusHoldCalculator.isSuppressedByFocus(notif, state.focusUntilMs, state.nowMs) ||
                    notif.state == NotificationState.NOTIFICATION_STATE_HELD.name
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            DeepLinkRouter.parse(notif.link)?.let(onNavigateRoute)
                        },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                            Text(
                                text = notif.titleKey.ifBlank { notif.kind },
                                style = GuildTheme.typography.headline,
                                color = colors.textPrimary,
                            )
                            if (isCritical) {
                                GuildStatusPill(
                                    label = guildString(R.string.notif_critical_p0_badge),
                                    tone = GuildBadgeTone.CRITICAL,
                                    icon = GuildIcon.ALERT_CRITICAL,
                                )
                            } else if (suppressed) {
                                GuildStatusPill(
                                    label = guildString(R.string.notif_held_badge),
                                    tone = GuildBadgeTone.NEUTRAL,
                                    icon = GuildIcon.CLOCK_ETA,
                                )
                            }
                        }
                        if (notif.state == NotificationState.NOTIFICATION_STATE_UNREAD.name) {
                            TextButton(onClick = { onMarkRead(notif.id) }, modifier = Modifier.heightIn(min = 48.dp)) {
                                Text(text = guildString(L10nR.string.inbox__mark_read), style = GuildTheme.typography.label)
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun PreferenceToggle(
    label: String,
    checked: Boolean,
    onCheckedChange: (Boolean) -> Unit,
) {
    Row(
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
    ) {
        Text(text = label, style = GuildTheme.typography.caption, color = GuildTheme.colors.textSecondary)
        Switch(checked = checked, onCheckedChange = onCheckedChange)
    }
}
