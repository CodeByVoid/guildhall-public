package com.guildhall.android.feature.thread

import androidx.compose.foundation.BorderStroke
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
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.BuildJobStatusCard
import com.guildhall.android.feature.common.ExclusiveWindowBannerCard
import com.guildhall.android.feature.common.MemoryPressureBannerCard
import com.guildhall.android.feature.common.PrecomputedLogView
import com.guildhall.android.feature.home.resolveThreadStatusBadge
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.MessageRecord
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.v1.SideEffectAction
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffState
import com.guildhall.v1.ThreadVisibility
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_THREAD_SCREEN = "p05_thread_screen"
const val TEST_TAG_THREAD_TIMELINE = "p05_thread_timeline"
const val TEST_TAG_THREAD_INTERRUPTED_CARD = "p05_interrupted_action_card"
const val TEST_TAG_THREAD_CONTINUE_BTN = "p05_continue_btn"
const val TEST_TAG_THREAD_RESTART_BTN = "p05_restart_btn"
const val TEST_TAG_THREAD_COMPOSER_INPUT = "p05_composer_input"
const val TEST_TAG_THREAD_SEND_BTN = "p05_send_btn"
const val TEST_TAG_THREAD_STOP_BTN = "p05_stop_btn"
const val TEST_TAG_THREAD_QUEUED_STRIP = "p05_queued_strip"
const val TEST_TAG_THREAD_CATCHUP_CARD = "p05_catchup_card"
const val TEST_TAG_THREAD_MSG_PREFIX = "p05_msg_seq_"
const val TEST_TAG_THREAD_HIGHLIGHT_PILL = "p05_highlight_seq_pill"

/**
 * P05 Thread Screen (Dev Plan §9.1, §10.2, §10.4, §10.8, §19.19, WP-204/WP-211):
 * - High-performance `LazyColumn` timeline with stable `key` + `contentType`
 * - `AndroidView` + `TextView` + `PrecomputedTextCompat` (`PrecomputedLogView`) for long build/tool logs
 * - V6 Exclusive window banner (`{start}`, `{end}`, `{countdown}`), manual `"Run heavy jobs now"` attribution,
 *   queue position + nullable ETA, and memory-pressure banner
 * - Fixed bottom Interrupted action card separating Confirmed vs Uncertain side effects with explicit
 *   `ResolveSideEffect` (Check done / Run again / Discard) + Continue / Restart (NEVER auto-replayed)
 * - Full §9.1 mobile respond actions: Queue/Steer/Comment, Stop, Edit/Withdraw queued message,
 *   Catch-up card edit, Reactions, Pin decision, Release sign-off (never "Approve"), Red-line Feishu-only card
 * - Deep-link `?seq=<n>` scroll and visual highlight
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun ThreadScreen(
    state: ThreadUiState,
    onComposerTextChange: (String) -> Unit,
    onComposerModeChange: (ThreadComposerMode) -> Unit,
    onSendClick: () -> Unit,
    onStopClick: () -> Unit,
    onContinueNoteChange: (String) -> Unit,
    onContinueClick: () -> Unit,
    onRestartClick: () -> Unit,
    onResolveSideEffect: (sideEffectId: String, action: SideEffectAction) -> Unit,
    onBeginEditQueued: (MessageRecord) -> Unit,
    onEditingQueuedTextChange: (String) -> Unit,
    onSaveEditQueued: () -> Unit,
    onCancelEditQueued: () -> Unit,
    onWithdrawQueued: (messageId: String) -> Unit,
    onToggleReaction: (messageId: String, emoji: String) -> Unit,
    onPinDecision: (messageId: String, what: String, why: String) -> Unit,
    onEditCatchUp: (newText: String) -> Unit,
    onAnswerQuestion: (answer: String) -> Unit,
    onSignOffRelease: (requestId: String, decision: SignOffDecision) -> Unit,
    onCancelJob: (jobId: String) -> Unit,
    onRetryJob: (jobId: String) -> Unit,
    onBack: (() -> Unit)? = null,
    zoneId: ZoneId = ZoneId.systemDefault(),
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val listState = rememberLazyListState()

    var pinTargetMessage by remember { mutableStateOf<MessageRecord?>(null) }
    var pinWhatText by remember { mutableStateOf("") }
    var pinWhyText by remember { mutableStateOf("") }

    var editingCatchUp by remember { mutableStateOf(false) }
    var catchUpDraft by remember { mutableStateOf("") }

    // Deep-link ?seq=<n> scroll to target item.
    LaunchedEffect(state.highlightedSeq, state.highlightedItemIndex) {
        val targetIndex = state.highlightedItemIndex
        if (targetIndex != null && targetIndex in state.timelineItems.indices) {
            listState.scrollToItem(targetIndex)
        }
    }

    if (pinTargetMessage != null) {
        val target = pinTargetMessage!!
        AlertDialog(
            onDismissRequest = { pinTargetMessage = null },
            title = {
                Text(
                    text = guildString(R.string.thread_decision_pin_action),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
            },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    OutlinedTextField(
                        value = pinWhatText,
                        onValueChange = { pinWhatText = it },
                        modifier = Modifier.fillMaxWidth(),
                        shape = GuildRadii.InputShape,
                        label = { Text(guildString(R.string.thread_decision_what_hint)) },
                    )
                    OutlinedTextField(
                        value = pinWhyText,
                        onValueChange = { pinWhyText = it },
                        modifier = Modifier.fillMaxWidth(),
                        shape = GuildRadii.InputShape,
                        label = { Text(guildString(R.string.thread_decision_why_hint)) },
                    )
                }
            },
            confirmButton = {
                Button(
                    onClick = {
                        onPinDecision(target.id, pinWhatText, pinWhyText)
                        pinTargetMessage = null
                        pinWhatText = ""
                        pinWhyText = ""
                    },
                    shape = GuildRadii.ButtonShape,
                ) {
                    Text(guildString(L10nR.string.common__save))
                }
            },
            dismissButton = {
                TextButton(onClick = { pinTargetMessage = null }) {
                    Text(guildString(L10nR.string.common__cancel))
                }
            },
        )
    }

    if (editingCatchUp) {
        AlertDialog(
            onDismissRequest = { editingCatchUp = false },
            title = {
                Text(
                    text = guildString(R.string.thread_catchup_edit),
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                )
            },
            text = {
                OutlinedTextField(
                    value = catchUpDraft,
                    onValueChange = { catchUpDraft = it },
                    modifier = Modifier.fillMaxWidth(),
                    shape = GuildRadii.InputShape,
                    minLines = 3,
                )
            },
            confirmButton = {
                Button(
                    onClick = {
                        onEditCatchUp(catchUpDraft)
                        editingCatchUp = false
                    },
                    shape = GuildRadii.ButtonShape,
                ) {
                    Text(guildString(L10nR.string.common__save))
                }
            },
            dismissButton = {
                TextButton(onClick = { editingCatchUp = false }) {
                    Text(guildString(L10nR.string.common__cancel))
                }
            },
        )
    }

    Column(
        modifier = modifier
            .testTag(TEST_TAG_THREAD_SCREEN)
            .fillMaxSize(),
    ) {
        // Compact Thread Header
        ThreadHeaderBar(
            state = state,
            onBack = onBack,
        )

        // Scrollable high-performance LazyColumn timeline
        LazyColumn(
            state = listState,
            modifier = Modifier
                .testTag(TEST_TAG_THREAD_TIMELINE)
                .weight(1f)
                .fillMaxWidth(),
            contentPadding = PaddingValues(GuildSpacing.S4),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
        ) {
            // Catch-up card at top of thread when present
            val catchUp = state.threadState.catchUp
            if (catchUp != null && catchUp.text.isNotBlank()) {
                item(key = "thread_catchup_card", contentType = "catchup_card") {
                    CatchUpCardSection(
                        text = catchUp.text,
                        coversUpToSeq = catchUp.coversUpToSeq,
                        onEditClick = {
                            catchUpDraft = catchUp.text
                            editingCatchUp = true
                        },
                    )
                }
            }

            if (state.timelineItems.isEmpty()) {
                item(key = "thread_empty", contentType = "empty_state") {
                    GuildEmptyState(
                        message = guildString(R.string.thread_timeline_empty),
                        icon = GuildIcon.THREAD,
                    )
                }
            } else {
                items(
                    items = state.timelineItems,
                    key = { it.key },
                    contentType = { it.contentType },
                ) { item ->
                    ThreadTimelineItemCard(
                        item = item,
                        state = state,
                        zoneId = zoneId,
                        onToggleReaction = onToggleReaction,
                        onOpenPinDialog = { msg ->
                            pinTargetMessage = msg
                            pinWhatText = msg.text.take(160)
                            pinWhyText = ""
                        },
                        onAnswerQuestion = onAnswerQuestion,
                        onSignOffRelease = onSignOffRelease,
                        onCancelJob = onCancelJob,
                        onRetryJob = onRetryJob,
                    )
                }
            }
        }

        // V6 Banners stacked cleanly above the bottom action / composer dock
        if (state.windowBanner != null || state.memoryPressure != null) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                if (state.windowBanner != null) {
                    ExclusiveWindowBannerCard(banner = state.windowBanner)
                }
                if (state.memoryPressure != null) {
                    MemoryPressureBannerCard(model = state.memoryPressure)
                }
            }
        }

        // Queued messages strip with Edit & Withdraw (§9.1)
        if (state.threadState.queued.isNotEmpty()) {
            QueuedMessagesStrip(
                queued = state.threadState.queued,
                editingMessageId = state.editingQueuedMessageId,
                editingText = state.editingQueuedText,
                onBeginEdit = onBeginEditQueued,
                onEditingTextChange = onEditingQueuedTextChange,
                onSaveEdit = onSaveEditQueued,
                onCancelEdit = onCancelEditQueued,
                onWithdraw = onWithdrawQueued,
            )
        }

        // Fixed bottom action card on Interrupted threads (Dev Plan §9.4, WP-204/WP-211)
        if (state.isInterrupted) {
            InterruptedFixedBottomCard(
                summary = state.interruptedSummary,
                continueNote = state.continueNoteText,
                onContinueNoteChange = onContinueNoteChange,
                onContinue = onContinueClick,
                onRestart = onRestartClick,
                onResolveSideEffect = onResolveSideEffect,
            )
        }

        // Error feedback line if any action failed
        if (!state.errorMessage.isNullOrBlank()) {
            Text(
                text = state.errorMessage,
                style = GuildTheme.typography.caption,
                color = colors.statusCritical,
                modifier = Modifier.padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S1),
            )
        }

        // Bottom composer dock (Queue / Steer / Comment + Send + Stop)
        ThreadComposerDock(
            composerText = state.composerText,
            composerMode = state.composerMode,
            isTurnRunning = state.isTurnRunning,
            isBusy = state.isBusy,
            onTextChange = onComposerTextChange,
            onModeChange = onComposerModeChange,
            onSend = onSendClick,
            onStop = onStopClick,
        )
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ThreadHeaderBar(
    state: ThreadUiState,
    onBack: (() -> Unit)?,
) {
    val colors = GuildTheme.colors
    val thread = state.threadState.thread
    val title = thread?.title?.ifBlank { state.threadId } ?: state.threadId
    val isPrivate = thread?.visibility == ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
    val (statusLabel, statusTone) = resolveThreadStatusBadge(thread?.status.orEmpty())

    Surface(
        modifier = Modifier.fillMaxWidth(),
        color = colors.surfacePrimary,
        border = BorderStroke(1.dp, colors.borderSubtle),
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S2),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                if (onBack != null) {
                    TextButton(
                        onClick = onBack,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                    }
                }
                Text(
                    text = title,
                    style = GuildTheme.typography.title,
                    color = colors.textPrimary,
                    modifier = Modifier.weight(1f),
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                GuildStatusPill(label = statusLabel, tone = statusTone, icon = GuildIcon.THREAD)
                if (isPrivate) {
                    GuildStatusPill(
                        label = guildString(L10nR.string.thread__visibility__private),
                        tone = GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.PRIVACY,
                    )
                }
                if (state.highlightedSeq != null) {
                    GuildStatusPill(
                        label = guildString(R.string.deep_link_thread_seq, state.highlightedSeq),
                        tone = GuildBadgeTone.INFO,
                        icon = GuildIcon.THREAD,
                        modifier = Modifier.testTag(TEST_TAG_THREAD_HIGHLIGHT_PILL),
                    )
                }
            }
        }
    }
}

@Composable
private fun CatchUpCardSection(
    text: String,
    coversUpToSeq: Long,
    onEditClick: () -> Unit,
) {
    val colors = GuildTheme.colors
    GuildCard(modifier = Modifier.testTag(TEST_TAG_THREAD_CATCHUP_CARD).fillMaxWidth()) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                text = guildString(R.string.thread_catchup_title),
                style = GuildTheme.typography.headline,
                color = colors.textPrimary,
            )
            TextButton(
                onClick = onEditClick,
                modifier = Modifier.heightIn(min = 48.dp),
            ) {
                Text(guildString(R.string.thread_catchup_edit), style = GuildTheme.typography.label)
            }
        }
        Text(
            text = text,
            style = GuildTheme.typography.bodyCompact,
            color = colors.textSecondary,
        )
        if (coversUpToSeq > 0L) {
            Spacer(modifier = Modifier.height(GuildSpacing.S1))
            Text(
                text = guildString(R.string.thread_catchup_updated, coversUpToSeq),
                style = GuildTheme.typography.caption,
                color = colors.textMuted,
            )
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ThreadTimelineItemCard(
    item: ThreadTimelineItem,
    state: ThreadUiState,
    zoneId: ZoneId,
    onToggleReaction: (messageId: String, emoji: String) -> Unit,
    onOpenPinDialog: (MessageRecord) -> Unit,
    onAnswerQuestion: (String) -> Unit,
    onSignOffRelease: (requestId: String, decision: SignOffDecision) -> Unit,
    onCancelJob: (String) -> Unit,
    onRetryJob: (String) -> Unit,
) {
    val colors = GuildTheme.colors

    when (item) {
        is ThreadTimelineItem.UserMessage -> {
            MessageBubbleCard(
                message = item.message,
                isAgent = false,
                isComment = false,
                coderChipLabel = null,
                isHighlighted = item.isHighlighted,
                onToggleReaction = onToggleReaction,
                onOpenPinDialog = onOpenPinDialog,
            )
        }

        is ThreadTimelineItem.AgentMessage -> {
            MessageBubbleCard(
                message = item.message,
                isAgent = true,
                isComment = false,
                coderChipLabel = if (item.isCoderDispatch) {
                    guildString(R.string.thread_coder_chip, item.backendLabel)
                } else {
                    null
                },
                isHighlighted = item.isHighlighted,
                onToggleReaction = onToggleReaction,
                onOpenPinDialog = onOpenPinDialog,
            )
        }

        is ThreadTimelineItem.Comment -> {
            MessageBubbleCard(
                message = item.message,
                isAgent = false,
                isComment = true,
                coderChipLabel = null,
                isHighlighted = item.isHighlighted,
                onToggleReaction = onToggleReaction,
                onOpenPinDialog = onOpenPinDialog,
            )
        }

        is ThreadTimelineItem.SystemNotice -> {
            val palette = item.tone.resolveColors()
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.CardShape,
                color = palette.background,
                border = BorderStroke(1.dp, palette.border),
            ) {
                Row(
                    modifier = Modifier.padding(GuildSpacing.S3),
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    GuildIconImage(
                        icon = item.icon,
                        contentDescription = null,
                        modifier = Modifier.size(GuildSpacing.S4),
                        tint = palette.foreground,
                    )
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = item.title,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                        )
                        if (item.detail.isNotBlank()) {
                            Text(
                                text = item.detail,
                                style = GuildTheme.typography.caption,
                                color = colors.textSecondary,
                            )
                        }
                    }
                }
            }
        }

        is ThreadTimelineItem.StreamingDelta -> {
            GuildCard(elevated = true) {
                FlowRow(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    GuildStatusPill(
                        label = guildString(R.string.thread_streaming_badge),
                        tone = GuildBadgeTone.AI,
                        icon = GuildIcon.AI_SPARKLE,
                    )
                    if (item.isCoderDispatch) {
                        GuildStatusPill(
                            label = guildString(R.string.thread_coder_chip, item.backendLabel),
                            tone = GuildBadgeTone.INFO,
                            icon = GuildIcon.TERMINAL,
                        )
                    }
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Text(
                    text = item.streaming.text,
                    style = GuildTheme.typography.body,
                    color = colors.textPrimary,
                )
            }
        }

        is ThreadTimelineItem.PlanCard -> {
            GuildCard {
                Text(
                    text = guildString(R.string.thread_plan_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                for (step in item.steps) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        GuildStatusPill(
                            label = step.state.ifBlank { "pending" },
                            tone = if (step.state.equals("done", ignoreCase = true)) {
                                GuildBadgeTone.SUCCESS
                            } else {
                                GuildBadgeTone.INFO
                            },
                            icon = GuildIcon.CHECK_CIRCLE,
                        )
                        Text(
                            text = step.title,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                        )
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                }
            }
        }

        is ThreadTimelineItem.ToolCall -> {
            var expanded by rememberSaveable(item.key) {
                mutableStateOf(item.decodedLogText.isNotBlank())
            }
            GuildCard {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(
                            R.string.thread_tool_title,
                            item.tool.title.ifBlank { item.tool.tool.ifBlank { item.tool.callId } },
                        ),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                        modifier = Modifier.weight(1f),
                    )
                    GuildStatusPill(
                        label = item.tool.state.ifBlank { "running" },
                        tone = if (item.tool.exitCode != null && item.tool.exitCode != 0) {
                            GuildBadgeTone.CRITICAL
                        } else {
                            GuildBadgeTone.INFO
                        },
                        icon = GuildIcon.TERMINAL,
                    )
                }
                if (item.tool.inputSummary.isNotBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = item.tool.inputSummary,
                        style = GuildTheme.typography.monoSmall,
                        color = colors.textSecondary,
                    )
                }
                if (item.decodedLogText.isNotBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    TextButton(
                        onClick = { expanded = !expanded },
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = if (expanded) {
                                guildString(R.string.thread_tool_collapse_log)
                            } else {
                                guildString(R.string.thread_tool_expand_log)
                            },
                            style = GuildTheme.typography.label,
                        )
                    }
                    if (expanded) {
                        PrecomputedLogView(
                            logId = "tool_${item.tool.callId}",
                            logText = item.decodedLogText,
                        )
                    }
                }
            }
        }

        is ThreadTimelineItem.BuildCard -> {
            BuildJobStatusCard(
                job = item.job,
                window = state.windowStatus,
                queueManualWindow = state.queueManualWindow,
                nowMs = state.nowMs,
                zoneId = zoneId,
                logTailText = item.logTailText,
                canCancel = true,
                onCancel = { onCancelJob(item.job.id) },
                onRetry = { onRetryJob(item.job.id) },
            )
        }

        is ThreadTimelineItem.PinnedDecision -> {
            val palette = GuildBadgeTone.SUCCESS.resolveColors()
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.CardShape,
                color = palette.background,
                border = BorderStroke(1.dp, palette.border),
            ) {
                Column(
                    modifier = Modifier.padding(GuildSpacing.S3),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    GuildStatusPill(
                        label = guildString(R.string.thread_decision_pinned),
                        tone = GuildBadgeTone.SUCCESS,
                        icon = GuildIcon.CHECK_CIRCLE,
                    )
                    Text(
                        text = item.decision.what,
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    if (item.decision.why.isNotBlank()) {
                        Text(
                            text = item.decision.why,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textSecondary,
                        )
                    }
                }
            }
        }

        is ThreadTimelineItem.ApprovalNotice -> {
            // Strictly Feishu-only red-line approval status (Master Plan §0.2 item 13: NEVER show Approve button!)
            val palette = GuildBadgeTone.WARNING.resolveColors()
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.CardShape,
                color = palette.background,
                border = BorderStroke(1.dp, palette.border),
            ) {
                Column(
                    modifier = Modifier.padding(GuildSpacing.S3),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = guildString(R.string.thread_approval_title),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        GuildStatusPill(
                            label = item.approval.state.ifBlank { "pending" },
                            tone = GuildBadgeTone.WARNING,
                            icon = GuildIcon.ALERT_WARNING,
                        )
                    }
                    if (item.approval.summary.isNotBlank()) {
                        Text(
                            text = item.approval.summary,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                        )
                    }
                    Text(
                        text = guildString(R.string.thread_approval_feishu_only),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                }
            }
        }

        is ThreadTimelineItem.ReleaseSignOff -> {
            ReleaseSignOffCard(
                signOff = item.signOff,
                onSignOff = { onSignOffRelease(item.signOff.requestId, SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF) },
                onDecline = { onSignOffRelease(item.signOff.requestId, SignOffDecision.SIGN_OFF_DECISION_DECLINE) },
            )
        }

        is ThreadTimelineItem.AgentQuestion -> {
            val palette = GuildBadgeTone.INFO.resolveColors()
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.CardShape,
                color = palette.background,
                border = BorderStroke(1.dp, palette.border),
            ) {
                Column(
                    modifier = Modifier.padding(GuildSpacing.S3),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                ) {
                    Text(
                        text = guildString(R.string.thread_question_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Text(
                        text = item.question.question,
                        style = GuildTheme.typography.body,
                        color = colors.textPrimary,
                    )
                    if (item.question.options.isNotEmpty()) {
                        FlowRow(
                            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                        ) {
                            for (opt in item.question.options) {
                                OutlinedButton(
                                    onClick = { onAnswerQuestion(opt) },
                                    shape = GuildRadii.ButtonShape,
                                    modifier = Modifier.heightIn(min = 48.dp),
                                ) {
                                    Text(opt, style = GuildTheme.typography.label)
                                }
                            }
                        }
                    }
                }
            }
        }

        is ThreadTimelineItem.OfflinePending -> {
            val palette = GuildBadgeTone.WARNING.resolveColors()
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.CardShape,
                color = palette.background,
                border = BorderStroke(1.dp, palette.border),
            ) {
                Column(
                    modifier = Modifier.padding(GuildSpacing.S3),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    GuildStatusPill(
                        label = guildString(R.string.thread_offline_pending),
                        tone = GuildBadgeTone.WARNING,
                        icon = GuildIcon.CLOCK_ETA,
                    )
                    Text(
                        text = item.text,
                        style = GuildTheme.typography.body,
                        color = colors.textPrimary,
                    )
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun MessageBubbleCard(
    message: MessageRecord,
    isAgent: Boolean,
    isComment: Boolean,
    coderChipLabel: String?,
    isHighlighted: Boolean,
    onToggleReaction: (messageId: String, emoji: String) -> Unit,
    onOpenPinDialog: (MessageRecord) -> Unit,
) {
    val colors = GuildTheme.colors
    val bgColor = when {
        isHighlighted -> colors.brandPrimaryTint
        isComment -> colors.accentCommentTint
        isAgent -> colors.surfacePrimary
        else -> colors.surfaceSecondary
    }
    val borderColor = when {
        isHighlighted -> colors.brandPrimary
        isComment -> colors.accentCommentBorder
        else -> colors.borderDefault
    }

    val tagMod = if (message.seq > 0L) {
        Modifier.testTag("$TEST_TAG_THREAD_MSG_PREFIX${message.seq}")
    } else {
        Modifier
    }

    Surface(
        modifier = tagMod.fillMaxWidth(),
        shape = GuildRadii.CardShape,
        color = bgColor,
        border = BorderStroke(if (isHighlighted) 2.dp else 1.dp, borderColor),
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (isComment) {
                        GuildStatusPill(
                            label = guildString(R.string.thread_comment_badge),
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.COMMENT,
                        )
                    } else if (isAgent) {
                        GuildStatusPill(
                            label = guildString(L10nR.string.common__app_name),
                            tone = GuildBadgeTone.AI,
                            icon = GuildIcon.AI_SPARKLE,
                        )
                    } else if (message.senderId.isNotBlank()) {
                        Text(
                            text = message.senderId,
                            style = GuildTheme.typography.label,
                            color = colors.textSecondary,
                        )
                    }
                    if (!coderChipLabel.isNullOrBlank()) {
                        GuildStatusPill(
                            label = coderChipLabel,
                            tone = GuildBadgeTone.INFO,
                            icon = GuildIcon.TERMINAL,
                        )
                    }
                }
                if (message.seq > 0L) {
                    Text(
                        text = "#${message.seq}",
                        style = GuildTheme.typography.monoSmall,
                        color = colors.textMuted,
                    )
                }
            }

            Text(
                text = message.text,
                style = GuildTheme.typography.body,
                color = colors.textPrimary,
            )

            // Existing reactions + quick reaction & pin decision actions.
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                for (reaction in message.reactions) {
                    OutlinedButton(
                        onClick = { onToggleReaction(message.id, reaction.emoji) },
                        shape = GuildRadii.PillShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = "${reaction.emoji} ${reaction.memberIds.size}",
                            style = GuildTheme.typography.label,
                        )
                    }
                }
                TextButton(
                    onClick = { onToggleReaction(message.id, "👍") },
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(guildString(R.string.thread_react_action), style = GuildTheme.typography.caption)
                }
                TextButton(
                    onClick = { onOpenPinDialog(message) },
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(guildString(R.string.thread_decision_pin_action), style = GuildTheme.typography.caption)
                }
            }
        }
    }
}

@Composable
private fun ReleaseSignOffCard(
    signOff: SignOffRequestRecord,
    onSignOff: () -> Unit,
    onDecline: () -> Unit,
) {
    val colors = GuildTheme.colors
    val isPending = signOff.state == SignOffState.SIGN_OFF_STATE_PENDING.name || signOff.state.isBlank()
    val palette = GuildBadgeTone.WARNING.resolveColors()

    Surface(
        modifier = Modifier.fillMaxWidth(),
        shape = GuildRadii.CardShape,
        color = palette.background,
        border = BorderStroke(1.dp, palette.border),
    ) {
        Column(
            modifier = Modifier.padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = guildString(L10nR.string.thread__signoff__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                GuildStatusPill(
                    label = guildString(R.string.thread_signoff_signers, signOff.signers.size, signOff.requiredSigners.coerceAtLeast(1)),
                    tone = if (isPending) GuildBadgeTone.WARNING else GuildBadgeTone.SUCCESS,
                    icon = GuildIcon.SIGNING,
                )
            }
            Text(
                text = "${signOff.appKey} · ${signOff.version} (#${signOff.buildNumber})",
                style = GuildTheme.typography.bodyCompact,
                color = colors.textSecondary,
            )
            if (isPending) {
                // Actionable on mobile (R6): strictly "Sign off release" / "Decline", NEVER "Approve".
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    Button(
                        onClick = onSignOff,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.thread__signoff__action),
                            style = GuildTheme.typography.label,
                        )
                    }
                    OutlinedButton(
                        onClick = onDecline,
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
}

@Composable
private fun QueuedMessagesStrip(
    queued: List<MessageRecord>,
    editingMessageId: String?,
    editingText: String,
    onBeginEdit: (MessageRecord) -> Unit,
    onEditingTextChange: (String) -> Unit,
    onSaveEdit: () -> Unit,
    onCancelEdit: () -> Unit,
    onWithdraw: (String) -> Unit,
) {
    val colors = GuildTheme.colors
    Surface(
        modifier = Modifier
            .testTag(TEST_TAG_THREAD_QUEUED_STRIP)
            .fillMaxWidth()
            .padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S1),
        shape = GuildRadii.CardShape,
        color = colors.surfaceSecondary,
        border = BorderStroke(1.dp, colors.borderDefault),
    ) {
        Column(
            modifier = Modifier.padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            Text(
                text = guildString(R.string.thread_queued_title, queued.size),
                style = GuildTheme.typography.label,
                color = colors.textSecondary,
            )
            for (msg in queued) {
                if (editingMessageId == msg.id) {
                    OutlinedTextField(
                        value = editingText,
                        onValueChange = onEditingTextChange,
                        modifier = Modifier.fillMaxWidth(),
                        shape = GuildRadii.InputShape,
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                        Button(
                            onClick = onSaveEdit,
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(guildString(R.string.thread_queued_save_edit), style = GuildTheme.typography.label)
                        }
                        TextButton(
                            onClick = onCancelEdit,
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text(guildString(L10nR.string.common__cancel), style = GuildTheme.typography.label)
                        }
                    }
                } else {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = msg.text,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                            maxLines = 2,
                            overflow = TextOverflow.Ellipsis,
                        )
                        Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                            TextButton(
                                onClick = { onBeginEdit(msg) },
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(guildString(R.string.thread_queued_edit), style = GuildTheme.typography.label)
                            }
                            TextButton(
                                onClick = { onWithdraw(msg.id) },
                                modifier = Modifier.heightIn(min = 48.dp),
                            ) {
                                Text(
                                    text = guildString(R.string.thread_queued_withdraw),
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

/**
 * Fixed bottom action card for Interrupted threads (Dev Plan §9.4, Master Plan 7.6 & Part 11.3):
 * Separates Confirmed vs Uncertain side effects with explicit Check done / Run again / Discard
 * (`ResolveSideEffect`) alongside Continue and Restart. NEVER replays external side effects automatically.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun InterruptedFixedBottomCard(
    summary: ThreadInterruptedSummary,
    continueNote: String,
    onContinueNoteChange: (String) -> Unit,
    onContinue: () -> Unit,
    onRestart: () -> Unit,
    onResolveSideEffect: (sideEffectId: String, action: SideEffectAction) -> Unit,
) {
    val colors = GuildTheme.colors
    val critPalette = GuildBadgeTone.CRITICAL.resolveColors()

    Surface(
        modifier = Modifier
            .testTag(TEST_TAG_THREAD_INTERRUPTED_CARD)
            .fillMaxWidth()
            .padding(horizontal = GuildSpacing.S4, vertical = GuildSpacing.S2),
        shape = GuildRadii.CardShape,
        color = critPalette.background,
        border = BorderStroke(1.dp, critPalette.border),
    ) {
        Column(
            modifier = Modifier.padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            Row(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                GuildIconImage(
                    icon = GuildIcon.ALERT_CRITICAL,
                    contentDescription = null,
                    modifier = Modifier.size(GuildSpacing.S5),
                    tint = critPalette.foreground,
                )
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = guildString(R.string.thread_interrupted_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    Text(
                        text = guildString(R.string.thread_interrupted_subtitle),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                }
            }

            // Confirmed side effects section.
            Text(
                text = guildString(R.string.thread_interrupted_confirmed, summary.confirmedCount),
                style = GuildTheme.typography.label,
                color = colors.statusSuccess,
            )
            if (summary.confirmedCount == 0) {
                Text(
                    text = guildString(R.string.thread_interrupted_none_confirmed),
                    style = GuildTheme.typography.caption,
                    color = colors.textSecondary,
                )
            } else {
                for (se in summary.confirmedSideEffects) {
                    Text(
                        text = "${se.kind} · ${se.target}",
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                }
                for (label in summary.confirmedLabels) {
                    Text(
                        text = label,
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                }
            }

            HorizontalDivider(color = colors.borderSubtle)

            // Uncertain side effects section with explicit ResolveSideEffect actions.
            Text(
                text = guildString(R.string.thread_interrupted_uncertain, summary.uncertainCount),
                style = GuildTheme.typography.label,
                color = colors.statusWarning,
            )
            if (summary.uncertainCount == 0) {
                Text(
                    text = guildString(R.string.thread_interrupted_none_uncertain),
                    style = GuildTheme.typography.caption,
                    color = colors.textSecondary,
                )
            } else {
                for (se in summary.uncertainSideEffects) {
                    UncertainSideEffectRow(
                        sideEffect = se,
                        onResolve = { action -> onResolveSideEffect(se.id, action) },
                    )
                }
                for (label in summary.uncertainLabels) {
                    Text(
                        text = label,
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                    )
                }
            }

            HorizontalDivider(color = colors.borderSubtle)

            OutlinedTextField(
                value = continueNote,
                onValueChange = onContinueNoteChange,
                modifier = Modifier.fillMaxWidth(),
                shape = GuildRadii.InputShape,
                singleLine = true,
                placeholder = {
                    Text(
                        text = guildString(R.string.thread_interrupted_note_hint),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textMuted,
                    )
                },
            )

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                Button(
                    onClick = onContinue,
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier
                        .testTag(TEST_TAG_THREAD_CONTINUE_BTN)
                        .heightIn(min = 48.dp)
                        .weight(1f),
                ) {
                    Text(
                        text = guildString(L10nR.string.thread__composer__continue),
                        style = GuildTheme.typography.label,
                    )
                }
                OutlinedButton(
                    onClick = onRestart,
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier
                        .testTag(TEST_TAG_THREAD_RESTART_BTN)
                        .heightIn(min = 48.dp)
                        .weight(1f),
                ) {
                    Text(
                        text = guildString(R.string.thread_interrupted_restart),
                        style = GuildTheme.typography.label,
                        color = colors.statusCritical,
                    )
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun UncertainSideEffectRow(
    sideEffect: SideEffectRecord,
    onResolve: (SideEffectAction) -> Unit,
) {
    val colors = GuildTheme.colors
    val warnPalette = GuildBadgeTone.WARNING.resolveColors()

    Surface(
        modifier = Modifier.fillMaxWidth(),
        shape = GuildRadii.TagShape,
        color = warnPalette.background,
        border = BorderStroke(1.dp, warnPalette.border),
    ) {
        Column(
            modifier = Modifier.padding(GuildSpacing.S2),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
        ) {
            Text(
                text = "${sideEffect.kind} · ${sideEffect.target}",
                style = GuildTheme.typography.monoSmall,
                color = colors.textPrimary,
            )
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                Button(
                    onClick = { onResolve(SideEffectAction.SIDE_EFFECT_ACTION_CHECKED_DONE) },
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(guildString(R.string.thread_interrupted_check_done), style = GuildTheme.typography.label)
                }
                OutlinedButton(
                    onClick = { onResolve(SideEffectAction.SIDE_EFFECT_ACTION_RUN_AGAIN) },
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(guildString(R.string.thread_interrupted_run_again), style = GuildTheme.typography.label)
                }
                OutlinedButton(
                    onClick = { onResolve(SideEffectAction.SIDE_EFFECT_ACTION_DISCARD) },
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(
                        text = guildString(R.string.thread_interrupted_discard),
                        style = GuildTheme.typography.label,
                        color = colors.statusCritical,
                    )
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ThreadComposerDock(
    composerText: String,
    composerMode: ThreadComposerMode,
    isTurnRunning: Boolean,
    isBusy: Boolean,
    onTextChange: (String) -> Unit,
    onModeChange: (ThreadComposerMode) -> Unit,
    onSend: () -> Unit,
    onStop: () -> Unit,
) {
    val colors = GuildTheme.colors

    Surface(
        modifier = Modifier.fillMaxWidth(),
        color = colors.surfacePrimary,
        border = BorderStroke(1.dp, colors.borderDefault),
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                FilterChip(
                    selected = composerMode == ThreadComposerMode.QUEUE,
                    onClick = { onModeChange(ThreadComposerMode.QUEUE) },
                    label = { Text(guildString(R.string.thread_composer_mode_queue), style = GuildTheme.typography.label) },
                )
                FilterChip(
                    selected = composerMode == ThreadComposerMode.STEER,
                    onClick = { onModeChange(ThreadComposerMode.STEER) },
                    label = { Text(guildString(R.string.thread_composer_mode_steer), style = GuildTheme.typography.label) },
                )
                FilterChip(
                    selected = composerMode == ThreadComposerMode.COMMENT,
                    onClick = { onModeChange(ThreadComposerMode.COMMENT) },
                    label = { Text(guildString(R.string.thread_composer_mode_comment), style = GuildTheme.typography.label) },
                )
                if (isTurnRunning) {
                    OutlinedButton(
                        onClick = onStop,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_THREAD_STOP_BTN)
                            .heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.thread__composer__stop),
                            style = GuildTheme.typography.label,
                            color = colors.statusCritical,
                        )
                    }
                }
            }

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                OutlinedTextField(
                    value = composerText,
                    onValueChange = onTextChange,
                    modifier = Modifier
                        .testTag(TEST_TAG_THREAD_COMPOSER_INPUT)
                        .weight(1f),
                    shape = GuildRadii.InputShape,
                    maxLines = 4,
                    placeholder = {
                        Text(
                            text = guildString(L10nR.string.thread__composer__placeholder),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textMuted,
                        )
                    },
                )
                val actionLabel = when (composerMode) {
                    ThreadComposerMode.STEER -> guildString(L10nR.string.thread__composer__steer)
                    ThreadComposerMode.COMMENT -> guildString(R.string.thread_comment_action)
                    ThreadComposerMode.QUEUE -> guildString(L10nR.string.thread__composer__send)
                }
                Button(
                    onClick = onSend,
                    enabled = !isBusy && composerText.isNotBlank(),
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier
                        .testTag(TEST_TAG_THREAD_SEND_BTN)
                        .heightIn(min = 48.dp),
                ) {
                    Text(text = actionLabel, style = GuildTheme.typography.label)
                }
            }
        }
    }
}
