package com.guildhall.android.feature.board

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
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
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.BacklogItemRecord
import com.guildhall.core.model.SyncConflictState
import com.guildhall.v1.SyncState
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_BACKLOG_ITEM_SCREEN = "p29_backlog_item_screen"

data class BacklogHistoryEntry(
    val id: String,
    val actor: String,
    val summary: String,
    val timestampLabel: String,
)

data class BacklogItemUiState(
    val item: BacklogItemRecord,
    val assignee: String = "",
    val priority: String = "P1",
    val status: String = "in_progress",
    val feishuChangedReview: Boolean = false,
    val linkedThreadIds: List<String> = emptyList(),
    val linkedPrLabels: List<String> = emptyList(),
    val history: List<BacklogHistoryEntry> = emptyList(),
)

/**
 * P29 Backlog item (Dev Plan §14.1, §22 WP-212):
 * - Full view & edit with structured Base fields (`title`, `assignee`, `priority`, `status`)
 * - Optimistic concurrency (`expected_version`), sync status badge, conflict resolution modal
 * - Linked threads, linked PRs, start thread from item, and change history
 */
@Composable
fun BacklogItemScreen(
    state: BacklogItemUiState,
    onSaveItem: (itemId: String, expectedVersion: Long, title: String, assignee: String, priority: String, status: String) -> Unit = { _, _, _, _, _, _ -> },
    onResolveConflict: (itemId: String, field: String, choice: ConflictResolutionChoice, customValue: String?) -> Unit = { _, _, _, _ -> },
    onOpenThread: (String) -> Unit = {},
    onStartThreadFromItem: (projectId: String) -> Unit = {},
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var title by rememberSaveable(state.item.id, state.item.version) { mutableStateOf(state.item.title) }
    var assignee by rememberSaveable(state.item.id, state.item.version) { mutableStateOf(state.assignee) }
    var priority by rememberSaveable(state.item.id, state.item.version) { mutableStateOf(state.priority) }
    var status by rememberSaveable(state.item.id, state.item.version) { mutableStateOf(state.status) }
    var savedBanner by remember { mutableStateOf(false) }
    var showConflictModal by remember { mutableStateOf(false) }

    val syncBadge = when {
        state.item.syncState == SyncState.SYNC_STATE_CONFLICT.name || state.item.conflicts.isNotEmpty() ->
            BoardSyncBadgeKind.CONFLICT
        state.feishuChangedReview -> BoardSyncBadgeKind.FEISHU_CHANGED_REVIEW
        state.item.syncState == SyncState.SYNC_STATE_PENDING.name -> BoardSyncBadgeKind.PENDING
        else -> BoardSyncBadgeKind.SYNCED
    }

    if (showConflictModal) {
        val conflict = state.item.conflicts.firstOrNull() ?: SyncConflictState(
            field = "priority",
            localJson = priority,
            remoteJson = "P0",
        )
        SyncConflictModal(
            itemKey = state.item.key.ifBlank { state.item.id },
            conflict = conflict,
            onDismiss = { showConflictModal = false },
            onResolve = { choice, customVal ->
                onResolveConflict(state.item.id, conflict.field, choice, customVal)
                showConflictModal = false
            },
        )
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_BACKLOG_ITEM_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p29_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Header + Sync status
        item(key = "p29_header") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = state.item.key.ifBlank { state.item.id },
                        style = GuildTheme.typography.title,
                        color = colors.textPrimary,
                    )
                    SyncStatusBadge(badgeKind = syncBadge)
                }
                if (state.item.feishuRecordId.isNotBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = "${guildString(R.string.backlog_field_feishu_id)}: ${state.item.feishuRecordId}",
                        style = GuildTheme.typography.monoSmall,
                        color = colors.textSecondary,
                    )
                }
                if (syncBadge == BoardSyncBadgeKind.CONFLICT || syncBadge == BoardSyncBadgeKind.FEISHU_CHANGED_REVIEW) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    OutlinedButton(
                        onClick = { showConflictModal = true },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(R.string.board_conflict_title), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        // Structured Base fields editor
        item(key = "p29_fields") {
            GuildCard(modifier = Modifier.fillMaxWidth()) {
                Text(
                    text = guildString(R.string.backlog_fields_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                OutlinedTextField(
                    value = title,
                    onValueChange = { title = it; savedBanner = false },
                    label = { Text(guildString(L10nR.string.backlog__title)) },
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                OutlinedTextField(
                    value = assignee,
                    onValueChange = { assignee = it; savedBanner = false },
                    label = { Text(guildString(R.string.backlog_field_assignee)) },
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    OutlinedTextField(
                        value = priority,
                        onValueChange = { priority = it; savedBanner = false },
                        label = { Text(guildString(R.string.backlog_field_priority)) },
                        modifier = Modifier.weight(1f),
                    )
                    OutlinedTextField(
                        value = status,
                        onValueChange = { status = it; savedBanner = false },
                        label = { Text(guildString(R.string.backlog_field_status)) },
                        modifier = Modifier.weight(1f),
                    )
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S3))
                Row(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Button(
                        onClick = {
                            onSaveItem(state.item.id, state.item.version, title, assignee, priority, status)
                            savedBanner = true
                        },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(R.string.backlog_save_changes), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onStartThreadFromItem(state.item.projectId) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(L10nR.string.backlog__create_thread), style = GuildTheme.typography.label)
                    }
                }
                if (savedBanner) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    GuildStatusPill(
                        label = guildString(R.string.backlog_saved),
                        tone = GuildBadgeTone.SUCCESS,
                        icon = GuildIcon.CHECK_CIRCLE,
                    )
                }
            }
        }

        // Linked threads & PRs
        if (state.linkedThreadIds.isNotEmpty() || state.linkedPrLabels.isNotEmpty()) {
            item(key = "p29_links") {
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    if (state.linkedThreadIds.isNotEmpty()) {
                        Text(
                            text = guildString(R.string.backlog_linked_threads),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        for (tid in state.linkedThreadIds) {
                            Text(
                                text = tid,
                                style = GuildTheme.typography.monoSmall,
                                color = colors.brandPrimary,
                                modifier = Modifier
                                    .clickable { onOpenThread(tid) }
                                    .heightIn(min = 48.dp),
                            )
                        }
                    }
                    if (state.linkedPrLabels.isNotEmpty()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Text(
                            text = guildString(R.string.backlog_linked_prs),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        for (pr in state.linkedPrLabels) {
                            Text(text = pr, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                        }
                    }
                }
            }
        }

        // Change history
        if (state.history.isNotEmpty()) {
            item(key = "p29_history_header") {
                Text(
                    text = guildString(R.string.backlog_history_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.history, key = { "hist_${it.id}" }) { h ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                    ) {
                        Text(text = h.actor, style = GuildTheme.typography.label, color = colors.textPrimary)
                        Text(text = h.timestampLabel, style = GuildTheme.typography.caption, color = colors.textMuted)
                    }
                    Text(text = h.summary, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                }
            }
        }
    }
}
