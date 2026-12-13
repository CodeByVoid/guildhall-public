package com.guildhall.android.feature.board

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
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
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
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
import com.guildhall.core.designsystem.GuildEmptyState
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

const val TEST_TAG_BOARD_SCREEN = "p22_project_board_screen"
const val TEST_TAG_BOARD_CARD_PREFIX = "p22_card_"
const val TEST_TAG_BOARD_CONFLICT_MODAL = "p22_conflict_modal"

enum class BoardColumnKind(val wireColumn: String) {
    TODO("todo"),
    IN_PROGRESS("in_progress"),
    REVIEW("review"),
    DONE("done"),
}

enum class ConflictResolutionChoice {
    KEEP_LOCAL,
    KEEP_REMOTE,
    CUSTOM,
}

enum class BoardSyncBadgeKind {
    SYNCED,
    PENDING,
    FEISHU_CHANGED_REVIEW,
    CONFLICT,
}

data class BoardCardUiItem(
    val item: BacklogItemRecord,
    val feishuChangedReview: Boolean = false,
) {
    val column: BoardColumnKind
        get() = when (item.card?.column?.lowercase().orEmpty()) {
            "in_progress", "doing" -> BoardColumnKind.IN_PROGRESS
            "review", "in_review" -> BoardColumnKind.REVIEW
            "done" -> BoardColumnKind.DONE
            else -> BoardColumnKind.TODO
        }

    val syncBadgeKind: BoardSyncBadgeKind
        get() = when {
            item.syncState == SyncState.SYNC_STATE_CONFLICT.name || item.conflicts.isNotEmpty() ->
                BoardSyncBadgeKind.CONFLICT
            feishuChangedReview || item.syncState.equals("FEISHU_REVIEW", ignoreCase = true) ->
                BoardSyncBadgeKind.FEISHU_CHANGED_REVIEW
            item.syncState == SyncState.SYNC_STATE_PENDING.name ->
                BoardSyncBadgeKind.PENDING
            else -> BoardSyncBadgeKind.SYNCED
        }
}

data class ProjectBoardUiState(
    val projectId: String,
    val projectName: String = "",
    val cards: List<BoardCardUiItem> = emptyList(),
)

/**
 * P22 Project board (Kanban) (Dev Plan §14.1, §22 WP-212):
 * - Columns: To do, In progress, In review, Done; moves pass `expected_version`
 * - Badges: Synced, Pending, amber `"Changed in Feishu, review"` (`"飞书中已变更，请查看"`), red Conflict
 * - Side-by-side Conflict Resolution modal (`Keep Local` / `Keep Remote` / `Custom`)
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun ProjectBoardScreen(
    state: ProjectBoardUiState,
    onOpenBacklogItem: (String) -> Unit = {},
    onMoveCard: (itemId: String, targetColumn: String, expectedVersion: Long) -> Unit = { _, _, _ -> },
    onResolveConflict: (itemId: String, field: String, choice: ConflictResolutionChoice, customValue: String?) -> Unit = { _, _, _, _ -> },
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var selectedColumn by rememberSaveable(state.projectId) { mutableStateOf<BoardColumnKind?>(null) }
    var activeConflictItem by remember { mutableStateOf<BoardCardUiItem?>(null) }

    val columnsToRender = selectedColumn?.let { listOf(it) } ?: BoardColumnKind.entries

    // Side-by-side Conflict Resolution Modal
    val conflictTarget = activeConflictItem
    if (conflictTarget != null) {
        val conflict = conflictTarget.item.conflicts.firstOrNull() ?: SyncConflictState(
            field = "title",
            localJson = conflictTarget.item.title,
            remoteJson = conflictTarget.item.title,
        )
        SyncConflictModal(
            itemKey = conflictTarget.item.key.ifBlank { conflictTarget.item.id },
            conflict = conflict,
            onDismiss = { activeConflictItem = null },
            onResolve = { choice, customText ->
                onResolveConflict(conflictTarget.item.id, conflict.field, choice, customText)
                activeConflictItem = null
            },
        )
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_BOARD_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p22_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        // Column filter bar
        item(key = "p22_col_bar") {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                FilterChip(
                    selected = selectedColumn == null,
                    onClick = { selectedColumn = null },
                    label = { Text(guildString(R.string.home_filter_all)) },
                )
                BoardColumnKind.entries.forEach { col ->
                    FilterChip(
                        selected = selectedColumn == col,
                        onClick = { selectedColumn = col },
                        label = { Text(boardColumnLabel(col)) },
                    )
                }
            }
        }

        if (state.cards.isEmpty()) {
            item(key = "p22_empty") {
                GuildEmptyState(message = guildString(L10nR.string.board__empty), icon = GuildIcon.BOARD)
            }
        } else {
            for (col in columnsToRender) {
                val colCards = state.cards.filter { it.column == col }
                item(key = "p22_header_${col.wireColumn}") {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = boardColumnLabel(col),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        GuildStatusPill(label = colCards.size.toString(), tone = GuildBadgeTone.NEUTRAL)
                    }
                }
                items(items = colCards, key = { "card_${it.item.id}" }) { cardUi ->
                    val nextColumn = when (cardUi.column) {
                        BoardColumnKind.TODO -> BoardColumnKind.IN_PROGRESS
                        BoardColumnKind.IN_PROGRESS -> BoardColumnKind.REVIEW
                        BoardColumnKind.REVIEW -> BoardColumnKind.DONE
                        BoardColumnKind.DONE -> BoardColumnKind.TODO
                    }
                    GuildCard(
                        modifier = Modifier
                            .testTag("$TEST_TAG_BOARD_CARD_PREFIX${cardUi.item.id}")
                            .fillMaxWidth()
                            .clickable { onOpenBacklogItem(cardUi.item.id) },
                    ) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(
                                text = cardUi.item.key.ifBlank { cardUi.item.id },
                                style = GuildTheme.typography.monoSmall,
                                color = colors.textSecondary,
                            )
                            GuildStatusPill(
                                label = guildString(R.string.board_version_label, cardUi.item.card?.version ?: cardUi.item.version),
                                tone = GuildBadgeTone.NEUTRAL,
                            )
                        }
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(
                            text = cardUi.item.title,
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        FlowRow(
                            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            SyncStatusBadge(badgeKind = cardUi.syncBadgeKind)
                        }
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                            OutlinedButton(
                                onClick = {
                                    val expectedVer = cardUi.item.card?.version ?: cardUi.item.version
                                    onMoveCard(cardUi.item.id, nextColumn.wireColumn, expectedVer)
                                },
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = guildString(R.string.board_move_to, boardColumnLabel(nextColumn)),
                                    style = GuildTheme.typography.label,
                                )
                            }
                            if (cardUi.syncBadgeKind == BoardSyncBadgeKind.CONFLICT || cardUi.syncBadgeKind == BoardSyncBadgeKind.FEISHU_CHANGED_REVIEW) {
                                Button(
                                    onClick = { activeConflictItem = cardUi },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(
                                        text = guildString(R.string.board_conflict_title),
                                        style = GuildTheme.typography.label,
                                    )
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
fun SyncStatusBadge(
    badgeKind: BoardSyncBadgeKind,
    modifier: Modifier = Modifier,
) {
    when (badgeKind) {
        BoardSyncBadgeKind.SYNCED -> GuildStatusPill(
            label = guildString(R.string.board_sync_synced),
            tone = GuildBadgeTone.SUCCESS,
            icon = GuildIcon.CHECK_CIRCLE,
            modifier = modifier,
        )
        BoardSyncBadgeKind.PENDING -> GuildStatusPill(
            label = guildString(R.string.board_sync_pending),
            tone = GuildBadgeTone.INFO,
            icon = GuildIcon.CLOCK_ETA,
            modifier = modifier,
        )
        BoardSyncBadgeKind.FEISHU_CHANGED_REVIEW -> GuildStatusPill(
            label = guildString(R.string.board_sync_feishu_review),
            tone = GuildBadgeTone.WARNING,
            icon = GuildIcon.ALERT_WARNING,
            modifier = modifier,
        )
        BoardSyncBadgeKind.CONFLICT -> GuildStatusPill(
            label = guildString(R.string.board_sync_conflict),
            tone = GuildBadgeTone.CRITICAL,
            icon = GuildIcon.ALERT_CRITICAL,
            modifier = modifier,
        )
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun SyncConflictModal(
    itemKey: String,
    conflict: SyncConflictState,
    onDismiss: () -> Unit,
    onResolve: (choice: ConflictResolutionChoice, customValue: String?) -> Unit,
) {
    val colors = GuildTheme.colors
    var customValue by rememberSaveable(itemKey, conflict.field) { mutableStateOf("") }

    AlertDialog(
        modifier = Modifier.testTag(TEST_TAG_BOARD_CONFLICT_MODAL),
        onDismissRequest = onDismiss,
        title = {
            Text(
                text = "${guildString(R.string.board_conflict_title)} · $itemKey (${conflict.field})",
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
        },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    Surface(
                        modifier = Modifier.weight(1f),
                        shape = GuildRadii.InputShape,
                        color = colors.surfaceSecondary,
                        border = BorderStroke(1.dp, colors.borderDefault),
                    ) {
                        Column(modifier = Modifier.padding(GuildSpacing.S2), verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                            Text(
                                text = guildString(R.string.board_conflict_local),
                                style = GuildTheme.typography.label,
                                color = colors.brandPrimary,
                            )
                            Text(
                                text = conflict.localJson.ifBlank { "—" },
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textPrimary,
                            )
                        }
                    }
                    Surface(
                        modifier = Modifier.weight(1f),
                        shape = GuildRadii.InputShape,
                        color = colors.statusWarningTint,
                        border = BorderStroke(1.dp, colors.statusWarningBorder),
                    ) {
                        Column(modifier = Modifier.padding(GuildSpacing.S2), verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                            Text(
                                text = guildString(R.string.board_conflict_remote),
                                style = GuildTheme.typography.label,
                                color = colors.statusWarning,
                            )
                            Text(
                                text = conflict.remoteJson.ifBlank { "—" },
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textPrimary,
                            )
                        }
                    }
                }

                OutlinedTextField(
                    value = customValue,
                    onValueChange = { customValue = it },
                    placeholder = { Text(guildString(R.string.board_conflict_custom_hint)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )

                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    Button(
                        onClick = { onResolve(ConflictResolutionChoice.KEEP_LOCAL, null) },
                        shape = GuildRadii.ButtonShape,
                    ) {
                        Text(guildString(R.string.board_conflict_keep_local), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onResolve(ConflictResolutionChoice.KEEP_REMOTE, null) },
                        shape = GuildRadii.ButtonShape,
                    ) {
                        Text(guildString(R.string.board_conflict_keep_remote), style = GuildTheme.typography.label)
                    }
                    OutlinedButton(
                        onClick = { onResolve(ConflictResolutionChoice.CUSTOM, customValue) },
                        shape = GuildRadii.ButtonShape,
                    ) {
                        Text(guildString(R.string.board_conflict_custom), style = GuildTheme.typography.label)
                    }
                }
            }
        },
        confirmButton = {
            TextButton(onClick = onDismiss) {
                Text(guildString(L10nR.string.common__cancel), style = GuildTheme.typography.label)
            }
        },
    )
}

@Composable
internal fun boardColumnLabel(col: BoardColumnKind): String = when (col) {
    BoardColumnKind.TODO -> guildString(L10nR.string.board__column__todo)
    BoardColumnKind.IN_PROGRESS -> guildString(L10nR.string.board__column__in_progress)
    BoardColumnKind.REVIEW -> guildString(L10nR.string.board__column__review)
    BoardColumnKind.DONE -> guildString(L10nR.string.board__column__done)
}
