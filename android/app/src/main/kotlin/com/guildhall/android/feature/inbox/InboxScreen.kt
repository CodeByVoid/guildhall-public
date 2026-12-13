package com.guildhall.android.feature.inbox

import androidx.compose.foundation.BorderStroke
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
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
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
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.AlertRoutedRecord
import com.guildhall.core.model.ApprovalState
import com.guildhall.core.model.HandoverItemRecord
import com.guildhall.core.model.NotificationRecord
import com.guildhall.core.model.OwnershipTransferRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.TwoPersonRequestRecord
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.v1.NotificationState
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffState
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_INBOX_SCREEN = "p09_inbox_screen"
const val TEST_TAG_INBOX_FEISHU_APPROVAL_PREFIX = "p09_feishu_approval_"
const val TEST_TAG_INBOX_SIGNOFF_PREFIX = "p09_signoff_"
const val TEST_TAG_INBOX_OWNERSHIP_PREFIX = "p09_ownership_"
const val TEST_TAG_INBOX_TWO_PERSON_PREFIX = "p09_two_person_"

enum class InboxTabFilter {
    ALL,
    APPROVALS,
    MENTIONS,
    HANDOVERS,
    UNREAD,
}

data class InboxUiState(
    val currentMemberId: String = "",
    val notifications: List<NotificationRecord> = emptyList(),
    val routedAlerts: List<AlertRoutedRecord> = emptyList(),
    val feishuApprovals: List<ApprovalState> = emptyList(),
    val pendingSignoffs: List<SignOffRequestRecord> = emptyList(),
    val pendingOwnershipTransfers: List<OwnershipTransferRecord> = emptyList(),
    val twoPersonRequests: List<TwoPersonRequestRecord> = emptyList(),
    val handoverItems: List<HandoverItemRecord> = emptyList(),
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * P09 Inbox (Dev Plan §14.1, §22 WP-212; Master Plan R6, R30):
 * - Tabs: All / Approvals / Mentions / Handovers / Unread
 * - Non-release red-line approvals are Feishu-only (`"Open in Feishu"`, ZERO desktop/mobile Approve button per R6!)
 * - Release sign-off cards ARE actionable (`SignOffRelease`: `"Sign off release"` / `"Decline"`)
 * - Ownership Transfer 24h acceptance card (`AcceptOwnershipTransfer`)
 * - Two-person confirmation cards with strict non-self enforcement (R30: initiator cannot confirm own request)
 * - Mark read / Mark all read and deep-link navigation
 */
@Composable
fun InboxScreen(
    state: InboxUiState,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenInFeishu: (String) -> Unit = {},
    onSignOffRelease: (requestId: String, decision: SignOffDecision) -> Unit = { _, _ -> },
    onAcceptOwnershipTransfer: (transferId: String) -> Unit = {},
    onConfirmTwoPerson: (requestId: String) -> Unit = {},
    onMarkRead: (String) -> Unit = {},
    onMarkAllRead: () -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current
    var selectedTab by rememberSaveable { mutableStateOf(InboxTabFilter.ALL) }

    val showApprovals = selectedTab == InboxTabFilter.ALL || selectedTab == InboxTabFilter.APPROVALS || selectedTab == InboxTabFilter.UNREAD
    val showHandovers = selectedTab == InboxTabFilter.ALL || selectedTab == InboxTabFilter.HANDOVERS || selectedTab == InboxTabFilter.UNREAD
    val filteredNotifications = when (selectedTab) {
        InboxTabFilter.ALL -> state.notifications
        InboxTabFilter.APPROVALS -> state.notifications.filter { it.kind.contains("approval", true) || it.kind.contains("signoff", true) }
        InboxTabFilter.MENTIONS -> state.notifications.filter { it.kind.contains("mention", true) || it.kind.contains("tag", true) || it.kind.contains("needs_input", true) }
        InboxTabFilter.HANDOVERS -> state.notifications.filter { it.kind.contains("handover", true) }
        InboxTabFilter.UNREAD -> state.notifications.filter { it.state == NotificationState.NOTIFICATION_STATE_UNREAD.name }
    }
    val visibleAlerts = if (selectedTab == InboxTabFilter.ALL || selectedTab == InboxTabFilter.UNREAD) state.routedAlerts else emptyList()
    val visibleApprovals = if (showApprovals) state.feishuApprovals else emptyList()
    val visibleSignoffs = if (showApprovals) state.pendingSignoffs else emptyList()
    val visibleTransfers = if (showApprovals) state.pendingOwnershipTransfers else emptyList()
    val visibleTwoPerson = if (showApprovals) state.twoPersonRequests else emptyList()
    val visibleHandovers = if (showHandovers) state.handoverItems else emptyList()

    val isEmpty = visibleAlerts.isEmpty() &&
        visibleApprovals.isEmpty() &&
        visibleSignoffs.isEmpty() &&
        visibleTransfers.isEmpty() &&
        visibleTwoPerson.isEmpty() &&
        visibleHandovers.isEmpty() &&
        filteredNotifications.isEmpty()

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_INBOX_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        // Tabs + Mark all read bar
        item(key = "p09_tabs") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    InboxTabFilter.entries.forEach { tab ->
                        val label = when (tab) {
                            InboxTabFilter.ALL -> guildString(R.string.inbox_tab_all)
                            InboxTabFilter.APPROVALS -> guildString(R.string.inbox_tab_approvals)
                            InboxTabFilter.MENTIONS -> guildString(R.string.inbox_tab_mentions)
                            InboxTabFilter.HANDOVERS -> guildString(R.string.inbox_tab_handovers)
                            InboxTabFilter.UNREAD -> guildString(R.string.inbox_tab_unread)
                        }
                        FilterChip(
                            selected = selectedTab == tab,
                            onClick = { selectedTab = tab },
                            label = { Text(label) },
                        )
                    }
                }
                if (state.notifications.any { it.state == NotificationState.NOTIFICATION_STATE_UNREAD.name }) {
                    Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                        TextButton(onClick = onMarkAllRead, modifier = Modifier.heightIn(min = 48.dp)) {
                            Text(
                                text = guildString(L10nR.string.notifications__mark_all_read),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }
                }
            }
        }

        if (isEmpty) {
            item(key = "p09_empty") {
                GuildEmptyState(
                    message = guildString(L10nR.string.inbox__empty),
                    icon = GuildIcon.INBOX,
                )
            }
        } else {
            // 1. Feishu-only non-release approvals (V6 R6: ZERO Approve button, ONLY "Open in Feishu"!)
            items(items = visibleApprovals, key = { "feishu_app_${it.approvalId}" }) { approval ->
                val palette = GuildBadgeTone.WARNING.resolveColors()
                Surface(
                    modifier = Modifier
                        .testTag("$TEST_TAG_INBOX_FEISHU_APPROVAL_PREFIX${approval.approvalId}")
                        .fillMaxWidth(),
                    shape = GuildRadii.CardShape,
                    color = palette.background,
                    border = BorderStroke(1.dp, palette.border),
                ) {
                    Column(
                        modifier = Modifier.padding(GuildSpacing.S4),
                        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    ) {
                        GuildStatusPill(
                            label = guildString(R.string.thread_approval_title),
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.SIGNING,
                        )
                        Text(
                            text = approval.summary.ifBlank { approval.category },
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        Text(
                            text = guildString(R.string.inbox_feishu_approval_note),
                            style = GuildTheme.typography.caption,
                            color = colors.textSecondary,
                        )
                        OutlinedButton(
                            onClick = { onOpenInFeishu(approval.feishuInstance.ifBlank { approval.approvalId }) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = guildString(R.string.run_open_in_feishu),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }
                }
            }

            // 2. Actionable Release Sign-off cards (SignOffRelease allowed on mobile)
            items(items = visibleSignoffs, key = { "signoff_${it.requestId}" }) { signoff ->
                GuildCard(
                    modifier = Modifier
                        .testTag("$TEST_TAG_INBOX_SIGNOFF_PREFIX${signoff.requestId}")
                        .fillMaxWidth(),
                ) {
                    GuildStatusPill(
                        label = guildString(L10nR.string.thread__signoff__title),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.SIGNING,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = "${signoff.appKey} · v${signoff.version} (#${signoff.buildNumber})",
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Text(
                        text = guildString(R.string.thread_signoff_signers, signoff.signers.size, signoff.requiredSigners.coerceAtLeast(1)),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    if (signoff.state == SignOffState.SIGN_OFF_STATE_PENDING.name || signoff.state.isBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                            Button(
                                onClick = { onSignOffRelease(signoff.requestId, SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(text = guildString(L10nR.string.thread__signoff__action), style = GuildTheme.typography.label)
                            }
                            OutlinedButton(
                                onClick = { onSignOffRelease(signoff.requestId, SignOffDecision.SIGN_OFF_DECISION_DECLINE) },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = guildString(L10nR.string.thread__signoff__decline),
                                    style = GuildTheme.typography.label,
                                    color = colors.statusCritical,
                                )
                            }
                        }
                    }
                }
            }

            // 3. Ownership Transfer 24h acceptance cards
            items(items = visibleTransfers, key = { "transfer_${it.id}" }) { transfer ->
                val remainingHours = (((transfer.expiresAt - state.nowMs).coerceAtLeast(0L)) / 3_600_000L).toInt()
                val expiryClock = GuildFormatters.formatClockTime(transfer.expiresAt, locale, use24Hour = true, zoneId = zoneId)
                val isTarget = state.currentMemberId.isBlank() || transfer.to?.memberId == state.currentMemberId
                GuildCard(
                    modifier = Modifier
                        .testTag("$TEST_TAG_INBOX_OWNERSHIP_PREFIX${transfer.id}")
                        .fillMaxWidth(),
                ) {
                    GuildStatusPill(
                        label = guildString(R.string.inbox_ownership_title),
                        tone = GuildBadgeTone.CRITICAL,
                        icon = GuildIcon.ROLES,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = guildString(L10nR.string.feishu__ownership__waiting),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Text(
                        text = guildString(R.string.inbox_ownership_expires, "$expiryClock (${remainingHours}h)"),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    if (isTarget) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Button(
                            onClick = { onAcceptOwnershipTransfer(transfer.id) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(text = guildString(R.string.inbox_ownership_accept), style = GuildTheme.typography.label)
                        }
                    }
                }
            }

            // 4. Two-person confirmation cards (R30 strict non-self enforcement)
            items(items = visibleTwoPerson, key = { "twoperson_${it.id}" }) { req ->
                val isSelfInitiator = state.currentMemberId.isNotBlank() && req.initiator?.memberId == state.currentMemberId
                GuildCard(
                    modifier = Modifier
                        .testTag("$TEST_TAG_INBOX_TWO_PERSON_PREFIX${req.id}")
                        .fillMaxWidth(),
                ) {
                    GuildStatusPill(
                        label = guildString(R.string.inbox_two_person_title),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.ROLES,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = req.summary.ifBlank { "${req.action} · ${req.target}" },
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Text(
                        text = guildString(R.string.inbox_two_person_initiated_by, req.initiator?.name.orEmpty().ifBlank { req.initiator?.memberId.orEmpty() }),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    if (isSelfInitiator) {
                        Text(
                            text = guildString(L10nR.string.admin__roles__self_confirm),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.statusWarning,
                        )
                    } else {
                        Button(
                            onClick = { onConfirmTwoPerson(req.id) },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(text = guildString(R.string.inbox_two_person_confirm), style = GuildTheme.typography.label)
                        }
                    }
                }
            }

            // 5. Handover items
            items(items = visibleHandovers, key = { "handover_${it.id}" }) { item ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f)) {
                            Text(text = item.summary.ifBlank { item.ref }, style = GuildTheme.typography.headline, color = colors.textPrimary)
                            Text(text = item.kind, style = GuildTheme.typography.caption, color = colors.textSecondary)
                        }
                        GuildStatusPill(label = item.state.ifBlank { "open" }, tone = GuildBadgeTone.INFO, icon = GuildIcon.HANDOVER)
                    }
                }
            }

            // 6. Routed alerts
            items(items = visibleAlerts, key = { "alert_${it.alertId}" }) { alert ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onNavigateRoute(GuildDeepLinkRoute.Alert(alert.alertId)) },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        GuildStatusPill(
                            label = alert.alertId,
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.ALERT_WARNING,
                        )
                        Text(
                            text = guildString(L10nR.string.common__open),
                            style = GuildTheme.typography.label,
                            color = colors.brandPrimary,
                        )
                    }
                }
            }

            // 7. Notifications / Mentions with Mark read and deep-link jump
            items(items = filteredNotifications, key = { "notif_${it.id}" }) { notif ->
                val isUnread = notif.state == NotificationState.NOTIFICATION_STATE_UNREAD.name
                GuildCard(
                    elevated = isUnread,
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            val parsed = DeepLinkRouter.parse(notif.link)
                            if (parsed != null) onNavigateRoute(parsed)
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
                            if (notif.ref.isNotBlank()) {
                                Text(text = notif.ref, style = GuildTheme.typography.caption, color = colors.textSecondary)
                            }
                        }
                        if (isUnread) {
                            TextButton(
                                onClick = { onMarkRead(notif.id) },
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(text = guildString(L10nR.string.inbox__mark_read), style = GuildTheme.typography.label)
                            }
                        }
                    }
                }
            }
        }
    }
}
