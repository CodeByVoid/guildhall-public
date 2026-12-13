package com.guildhall.android.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.data.stores.HubStatusUiSnapshot
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildProfileChip
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.HubStatusState
import com.guildhall.v1.DegradedKind
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_HUB_STATUS_INDICATOR = "hub_status_indicator"
const val TEST_TAG_HUB_STATUS_SHEET = "hub_status_sheet"

/**
 * V6 Global Header Hub Status Indicator (Dev Plan §7.13, Master Plan C27 CR11, WP-210):
 * - Completely HIDDEN while the hub is healthy (`!snapshot.indicator.visible`).
 * - Displays semantic icon + concise text + optional `+N` count when degraded or unreachable.
 * - Tapping opens [HubStatusSheet] with what is happening, expected duration, and what you can do.
 */
@Composable
fun HubStatusIndicator(
    snapshot: HubStatusUiSnapshot,
    onClick: () -> Unit,
    modifier: Modifier = Modifier,
) {
    if (!snapshot.indicator.visible) return

    val primaryKind = snapshot.indicator.primaryKind
    val chipText = resolveChipLabel(primaryKind, snapshot.status)
    val tone = resolveDegradedTone(primaryKind, snapshot.status)
    val icon = resolveDegradedIcon(primaryKind)
    val palette = tone.resolveColors()
    val a11yText = guildString(L10nR.string.hub__status__a11y, chipText)

    Surface(
        modifier = modifier
            .testTag(TEST_TAG_HUB_STATUS_INDICATOR)
            .heightIn(min = GuildSpacing.S8)
            .semantics(mergeDescendants = true) {
                contentDescription = a11yText
            }
            .clickable(role = Role.Button, onClick = onClick),
        shape = GuildRadii.PillShape,
        color = palette.background,
        border = BorderStroke(1.dp, palette.border),
    ) {
        Row(
            modifier = Modifier.padding(horizontal = GuildSpacing.S3, vertical = GuildSpacing.S1),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
        ) {
            GuildIconImage(
                icon = icon,
                contentDescription = null,
                modifier = Modifier.size(GuildSpacing.S4),
                tint = palette.foreground,
            )
            Text(
                text = chipText,
                style = GuildTheme.typography.label,
                color = palette.foreground,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            if (snapshot.indicator.extraCount > 0) {
                Text(
                    text = guildString(L10nR.string.hub__status__more, snapshot.indicator.extraCount),
                    style = GuildTheme.typography.micro,
                    color = palette.foreground,
                )
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun HubStatusSheet(
    snapshot: HubStatusUiSnapshot,
    nowMs: Long,
    onDismiss: () -> Unit,
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        shape = GuildRadii.ModalShape,
        containerColor = GuildTheme.colors.surfaceElevated,
    ) {
        HubStatusDetailContent(
            snapshot = snapshot,
            nowMs = nowMs,
            onClose = onDismiss,
            modifier = Modifier.padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S2),
        )
    }
}

@Composable
fun HubStatusDetailContent(
    snapshot: HubStatusUiSnapshot,
    nowMs: Long,
    onClose: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    Column(
        modifier = modifier
            .testTag(TEST_TAG_HUB_STATUS_SHEET)
            .fillMaxWidth()
            .verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                text = guildString(R.string.hub_status_sheet_title),
                style = GuildTheme.typography.title,
                color = colors.textPrimary,
            )
            val profileKey = normalizeProfileKey(snapshot.status?.profile?.name)
            if (profileKey != null) {
                val profileLabel = GuildFormatters.formatIcuSelect(
                    pattern = guildString(L10nR.string.hub__profile__chip),
                    params = mapOf("profile" to profileKey),
                )
                GuildProfileChip(label = profileLabel)
            }
        }

        for (reason in snapshot.activeReasons) {
            HubDegradedReasonCard(
                reason = reason,
                status = snapshot.status,
                retryInSeconds = snapshot.retryInSeconds,
                nowMs = nowMs,
                locale = locale,
            )
        }

        Spacer(modifier = Modifier.height(GuildSpacing.S1))
        Button(
            onClick = onClose,
            shape = GuildRadii.ButtonShape,
            modifier = Modifier
                .fillMaxWidth()
                .heightIn(min = 48.dp),
        ) {
            Text(
                text = guildString(L10nR.string.common__close),
                style = GuildTheme.typography.label,
            )
        }
        Spacer(modifier = Modifier.height(GuildSpacing.S4))
    }
}

@Composable
private fun HubDegradedReasonCard(
    reason: DegradedReasonState,
    status: HubStatusState?,
    retryInSeconds: Int?,
    nowMs: Long,
    locale: com.guildhall.core.l10n.GuildLocale,
) {
    val colors = GuildTheme.colors
    val tone = resolveDegradedTone(reason.kind, status)
    val icon = resolveDegradedIcon(reason.kind)
    val detail = resolveReasonCopy(reason.kind, status, retryInSeconds, nowMs, locale)

    GuildCard {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            GuildStatusPill(
                label = resolveChipLabel(reason.kind, status),
                tone = tone,
                icon = icon,
            )
        }
        Spacer(modifier = Modifier.height(GuildSpacing.S2))
        Text(
            text = detail.title,
            style = GuildTheme.typography.headline,
            color = colors.textPrimary,
        )
        Spacer(modifier = Modifier.height(GuildSpacing.S2))
        DetailRow(label = guildString(R.string.hub_status_what_label), body = detail.what)
        HorizontalDivider(
            modifier = Modifier.padding(vertical = GuildSpacing.S2),
            color = colors.borderSubtle,
        )
        DetailRow(label = guildString(R.string.hub_status_duration_label), body = detail.duration)
        HorizontalDivider(
            modifier = Modifier.padding(vertical = GuildSpacing.S2),
            color = colors.borderSubtle,
        )
        DetailRow(label = guildString(R.string.hub_status_action_label), body = detail.action)
    }
}

@Composable
private fun DetailRow(label: String, body: String) {
    Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
        Text(
            text = label,
            style = GuildTheme.typography.caption,
            color = GuildTheme.colors.textMuted,
        )
        Text(
            text = body,
            style = GuildTheme.typography.bodyCompact,
            color = GuildTheme.colors.textSecondary,
        )
    }
}

private data class ReasonCopy(
    val title: String,
    val what: String,
    val duration: String,
    val action: String,
)

@Composable
private fun resolveChipLabel(kind: String, status: HubStatusState?): String = when (kind) {
    DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name -> guildString(L10nR.string.hub__status__unreachable__chip)
    DegradedKind.DEGRADED_KIND_ON_BATTERY.name -> guildString(L10nR.string.hub__status__battery__chip)
    DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name -> guildString(L10nR.string.hub__status__memory__chip)
    DegradedKind.DEGRADED_KIND_DISK_LOW.name -> guildString(L10nR.string.hub__status__disk__chip)
    DegradedKind.DEGRADED_KIND_QUEUE_PAUSED.name -> guildString(L10nR.string.hub__status__queue_paused__chip)
    DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name -> {
        val end = status?.window?.end.orEmpty()
        guildString(L10nR.string.hub__status__window__chip, end)
    }
    else -> guildString(L10nR.string.hub__status__unreachable__chip)
}

@Composable
private fun resolveReasonCopy(
    kind: String,
    status: HubStatusState?,
    retryInSeconds: Int?,
    nowMs: Long,
    locale: com.guildhall.core.l10n.GuildLocale,
): ReasonCopy = when (kind) {
    DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name -> ReasonCopy(
        title = guildString(L10nR.string.hub__status__unreachable__title),
        what = guildString(L10nR.string.hub__status__unreachable__what),
        duration = if (retryInSeconds != null) {
            guildString(L10nR.string.hub__status__unreachable__retry, retryInSeconds)
        } else {
            guildString(L10nR.string.hub__status__unreachable)
        },
        action = guildString(L10nR.string.hub__status__unreachable__you_can),
    )
    DegradedKind.DEGRADED_KIND_ON_BATTERY.name -> {
        val mins = status?.ups?.minutesLeft ?: 0
        ReasonCopy(
            title = guildString(L10nR.string.hub__status__battery__title),
            what = guildString(L10nR.string.hub__status__on_battery__what),
            duration = guildString(L10nR.string.hub__status__battery__duration, mins),
            action = guildString(L10nR.string.hub__status__on_battery__you_can),
        )
    }
    DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name -> ReasonCopy(
        title = guildString(L10nR.string.hub__status__memory__title),
        what = guildString(L10nR.string.hub__status__memory__what),
        duration = guildString(L10nR.string.hub__status__memory__duration),
        action = guildString(L10nR.string.hub__status__memory__you_can),
    )
    DegradedKind.DEGRADED_KIND_DISK_LOW.name -> {
        val pct = status?.disk?.usedPercent ?: 0
        ReasonCopy(
            title = guildString(L10nR.string.hub__status__disk__title),
            what = guildString(L10nR.string.hub__status__disk__what, pct),
            duration = guildString(L10nR.string.hub__status__disk_low),
            action = guildString(L10nR.string.hub__status__disk__you_can),
        )
    }
    DegradedKind.DEGRADED_KIND_QUEUE_PAUSED.name -> {
        val by = status?.queue?.pausedBy?.ifEmpty { "Admin" } ?: "Admin"
        val at = status?.queue?.pausedAt?.let { GuildFormatters.formatClockTime(it, locale) }.orEmpty()
        ReasonCopy(
            title = guildString(L10nR.string.hub__status__queue_paused__title, by, at),
            what = guildString(L10nR.string.hub__status__queue_paused__what, by, at),
            duration = guildString(L10nR.string.hub__status__queue_paused__duration),
            action = guildString(L10nR.string.hub__status__queue_paused__you_can, by),
        )
    }
    DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name -> {
        val win = status?.window
        val endText = win?.end.orEmpty()
        val countdownSec = win?.nextEndAt?.let { ((it - nowMs) / 1_000L).coerceAtLeast(0L) } ?: 0L
        val countdownStr = GuildFormatters.formatCountdown(countdownSec, locale)
        ReasonCopy(
            title = guildString(L10nR.string.hub__status__window__title),
            what = guildString(L10nR.string.hub__status__window__what),
            duration = guildString(L10nR.string.hub__status__window__duration, endText, countdownStr),
            action = guildString(L10nR.string.hub__status__window__you_can, endText),
        )
    }
    else -> ReasonCopy(
        title = guildString(L10nR.string.hub__status__unreachable__title),
        what = guildString(L10nR.string.hub__status__unreachable__body),
        duration = guildString(L10nR.string.hub__status__unreachable),
        action = guildString(L10nR.string.hub__status__unreachable__action),
    )
}

private fun resolveDegradedTone(kind: String, status: HubStatusState?): GuildBadgeTone = when (kind) {
    DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name,
    DegradedKind.DEGRADED_KIND_ON_BATTERY.name -> GuildBadgeTone.CRITICAL
    DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name ->
        if (status?.memory?.pressure?.contains("CRITICAL") == true) GuildBadgeTone.CRITICAL else GuildBadgeTone.WARNING
    DegradedKind.DEGRADED_KIND_DISK_LOW.name ->
        if ((status?.disk?.level ?: 0) >= 2) GuildBadgeTone.CRITICAL else GuildBadgeTone.WARNING
    DegradedKind.DEGRADED_KIND_QUEUE_PAUSED.name -> GuildBadgeTone.WARNING
    DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name -> GuildBadgeTone.INFO
    else -> GuildBadgeTone.WARNING
}

private fun resolveDegradedIcon(kind: String): GuildIcon = when (kind) {
    DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name -> GuildIcon.ALERT_CRITICAL
    DegradedKind.DEGRADED_KIND_ON_BATTERY.name -> GuildIcon.UPS_BATTERY
    DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name -> GuildIcon.ALERT_WARNING
    DegradedKind.DEGRADED_KIND_DISK_LOW.name -> GuildIcon.ARCHIVE
    DegradedKind.DEGRADED_KIND_QUEUE_PAUSED.name -> GuildIcon.BUILD_QUEUE
    DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name -> GuildIcon.EXCLUSIVE_WINDOW
    else -> GuildIcon.HUB_STATUS
}

private fun normalizeProfileKey(wireProfile: String?): String? = when (wireProfile) {
    "HUB_PROFILE_LEAN" -> "lean"
    "HUB_PROFILE_STANDARD" -> "standard"
    "HUB_PROFILE_PLUS" -> "plus"
    else -> null
}
