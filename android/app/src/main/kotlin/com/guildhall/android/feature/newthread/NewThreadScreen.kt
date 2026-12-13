package com.guildhall.android.feature.newthread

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
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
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
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.guildString
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_NEW_THREAD_SCREEN = "p06_new_thread_screen"
const val TEST_TAG_NEW_THREAD_SHARED_CHIP = "p06_visibility_shared"
const val TEST_TAG_NEW_THREAD_PRIVATE_CHIP = "p06_visibility_private"
const val TEST_TAG_NEW_THREAD_PRIVATE_NOTICE = "p06_private_notice"
const val TEST_TAG_NEW_THREAD_BUDGET_PILL = "p06_budget_unlimited_pill"
const val TEST_TAG_NEW_THREAD_BUDGET_INPUT = "p06_budget_input"
const val TEST_TAG_NEW_THREAD_TITLE_INPUT = "p06_title_input"
const val TEST_TAG_NEW_THREAD_PROMPT_INPUT = "p06_prompt_input"
const val TEST_TAG_NEW_THREAD_CREATE_BTN = "p06_create_btn"

/**
 * P06 New thread Screen (Dev Plan §10.4, §22 WP-211; Master Plan 19.3, D2, R50):
 * - Project selector (Shared requires a project; Private supports project or scratch)
 * - Shared vs Private toggle with mandatory bilingual private-thread notice (D2)
 * - Executor / backend override chips
 * - Unlimited budget default (R50: shows "Unlimited" / "不限", ZERO budget warnings/banners when unset)
 * - Initial prompt composer + idempotent CreateThread button -> opens P05 Thread directly
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun NewThreadScreen(
    state: NewThreadUiState,
    onSelectProject: (String?) -> Unit,
    onSelectVisibility: (NewThreadVisibilityChoice) -> Unit,
    onSelectBackend: (NewThreadBackendOption) -> Unit,
    onTitleChange: (String) -> Unit,
    onPromptChange: (String) -> Unit,
    onBudgetChange: (String) -> Unit,
    onCreateClick: () -> Unit,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_NEW_THREAD_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        item(key = "p06_header") {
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
                    text = guildString(L10nR.string.thread__new__title),
                    style = GuildTheme.typography.titleLarge,
                    color = colors.textPrimary,
                    modifier = Modifier.weight(1f),
                )
            }
        }

        // Visibility selector: Shared vs Private + mandatory bilingual D2 private notice.
        item(key = "p06_visibility") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.thread__new__visibility),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    FilterChip(
                        selected = state.visibility == NewThreadVisibilityChoice.SHARED,
                        onClick = { onSelectVisibility(NewThreadVisibilityChoice.SHARED) },
                        modifier = Modifier.testTag(TEST_TAG_NEW_THREAD_SHARED_CHIP),
                        label = {
                            Text(
                                text = guildString(L10nR.string.thread__visibility__shared),
                                style = GuildTheme.typography.label,
                            )
                        },
                    )
                    FilterChip(
                        selected = state.visibility == NewThreadVisibilityChoice.PRIVATE,
                        onClick = { onSelectVisibility(NewThreadVisibilityChoice.PRIVATE) },
                        modifier = Modifier.testTag(TEST_TAG_NEW_THREAD_PRIVATE_CHIP),
                        label = {
                            Text(
                                text = guildString(L10nR.string.thread__visibility__private),
                                style = GuildTheme.typography.label,
                            )
                        },
                    )
                }

                Spacer(modifier = Modifier.height(GuildSpacing.S2))

                if (state.isPrivateNoticeVisible) {
                    val infoPalette = GuildBadgeTone.INFO.resolveColors()
                    Surface(
                        modifier = Modifier
                            .testTag(TEST_TAG_NEW_THREAD_PRIVATE_NOTICE)
                            .fillMaxWidth(),
                        shape = GuildRadii.InputShape,
                        color = infoPalette.background,
                        border = BorderStroke(1.dp, infoPalette.border),
                    ) {
                        Row(
                            modifier = Modifier.padding(GuildSpacing.S3),
                            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                            verticalAlignment = Alignment.Top,
                        ) {
                            GuildIconImage(
                                icon = GuildIcon.PRIVACY,
                                contentDescription = null,
                                modifier = Modifier.size(GuildSpacing.S5),
                                tint = infoPalette.foreground,
                            )
                            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                                Text(
                                    text = guildString(R.string.new_thread_visibility_private_title),
                                    style = GuildTheme.typography.headline,
                                    color = colors.textPrimary,
                                )
                                Text(
                                    text = guildString(L10nR.string.thread__visibility__private_note),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textPrimary,
                                )
                                Text(
                                    text = guildString(R.string.new_thread_visibility_private_body),
                                    style = GuildTheme.typography.caption,
                                    color = colors.textSecondary,
                                )
                            }
                        }
                    }
                } else {
                    Text(
                        text = guildString(R.string.new_thread_visibility_shared_desc),
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                    )
                }
            }
        }

        // Project selector.
        item(key = "p06_project") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.thread__new__project),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    if (state.visibility == NewThreadVisibilityChoice.PRIVATE) {
                        FilterChip(
                            selected = state.selectedProjectId.isNullOrBlank(),
                            onClick = { onSelectProject(null) },
                            label = {
                                Text(
                                    text = guildString(R.string.new_thread_scratch_option),
                                    style = GuildTheme.typography.label,
                                )
                            },
                        )
                    }
                    for (project in state.projects) {
                        FilterChip(
                            selected = state.selectedProjectId == project.id,
                            onClick = { onSelectProject(project.id) },
                            label = {
                                Text(
                                    text = project.name.ifBlank { project.id },
                                    style = GuildTheme.typography.label,
                                )
                            },
                        )
                    }
                }
            }
        }

        // Executor selector.
        item(key = "p06_backend") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.thread__new__backend),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                val defaultBackend = state.selectedProject?.defaultBackend?.ifBlank { "hermes" } ?: "hermes"
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    for (option in NewThreadBackendOption.entries) {
                        val label = when (option) {
                            NewThreadBackendOption.PROJECT_DEFAULT ->
                                guildString(R.string.new_thread_backend_default, defaultBackend)
                            NewThreadBackendOption.HERMES -> guildString(R.string.new_thread_backend_hermes)
                            NewThreadBackendOption.CLAUDE_CODE -> guildString(R.string.new_thread_backend_claude_code)
                            NewThreadBackendOption.CODEX -> guildString(R.string.new_thread_backend_codex)
                            NewThreadBackendOption.ACP -> guildString(R.string.new_thread_backend_acp)
                        }
                        FilterChip(
                            selected = state.backend == option,
                            onClick = { onSelectBackend(option) },
                            label = { Text(label, style = GuildTheme.typography.label) },
                        )
                    }
                }
            }
        }

        // Optional Budget cap (R50: null == Unlimited by default, ZERO warnings/banners unless set).
        item(key = "p06_budget") {
            GuildCard {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(R.string.new_thread_budget_title),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    if (state.budgetState is ThreadBudgetParseState.Unlimited) {
                        GuildStatusPill(
                            label = guildString(L10nR.string.budget__unlimited),
                            tone = GuildBadgeTone.NEUTRAL,
                            icon = GuildIcon.LEDGER,
                            modifier = Modifier.testTag(TEST_TAG_NEW_THREAD_BUDGET_PILL),
                        )
                    }
                }
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                OutlinedTextField(
                    value = state.budgetDollarsText,
                    onValueChange = onBudgetChange,
                    modifier = Modifier
                        .testTag(TEST_TAG_NEW_THREAD_BUDGET_INPUT)
                        .fillMaxWidth(),
                    shape = GuildRadii.InputShape,
                    singleLine = true,
                    placeholder = {
                        Text(
                            text = guildString(R.string.new_thread_budget_hint),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textMuted,
                        )
                    },
                    isError = state.budgetState is ThreadBudgetParseState.Invalid,
                )
            }
        }

        // Title + Initial prompt composer.
        item(key = "p06_composer") {
            GuildCard {
                Text(
                    text = guildString(R.string.new_thread_title_label),
                    style = GuildTheme.typography.label,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                OutlinedTextField(
                    value = state.title,
                    onValueChange = onTitleChange,
                    modifier = Modifier
                        .testTag(TEST_TAG_NEW_THREAD_TITLE_INPUT)
                        .fillMaxWidth(),
                    shape = GuildRadii.InputShape,
                    singleLine = true,
                    placeholder = {
                        Text(
                            text = guildString(R.string.new_thread_title_hint),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textMuted,
                        )
                    },
                )

                Spacer(modifier = Modifier.height(GuildSpacing.S3))

                Text(
                    text = guildString(R.string.new_thread_prompt_label),
                    style = GuildTheme.typography.label,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                OutlinedTextField(
                    value = state.initialPrompt,
                    onValueChange = onPromptChange,
                    modifier = Modifier
                        .testTag(TEST_TAG_NEW_THREAD_PROMPT_INPUT)
                        .fillMaxWidth(),
                    shape = GuildRadii.InputShape,
                    minLines = 4,
                    maxLines = 8,
                    placeholder = {
                        Text(
                            text = guildString(R.string.new_thread_prompt_hint),
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textMuted,
                        )
                    },
                )

                val validationMessage = when (state.validationError) {
                    NewThreadValidationError.PROJECT_REQUIRED_FOR_SHARED ->
                        guildString(R.string.new_thread_err_project_required)
                    NewThreadValidationError.TITLE_OR_PROMPT_REQUIRED ->
                        guildString(R.string.new_thread_err_input_required)
                    NewThreadValidationError.INVALID_BUDGET ->
                        guildString(R.string.new_thread_budget_invalid)
                    null -> null
                }
                if (validationMessage != null) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = validationMessage,
                        style = GuildTheme.typography.caption,
                        color = colors.statusCritical,
                    )
                }
                if (!state.submitError.isNullOrBlank()) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    Text(
                        text = state.submitError,
                        style = GuildTheme.typography.caption,
                        color = colors.statusCritical,
                    )
                }

                Spacer(modifier = Modifier.height(GuildSpacing.S3))

                Button(
                    onClick = onCreateClick,
                    enabled = !state.isSubmitting,
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier
                        .testTag(TEST_TAG_NEW_THREAD_CREATE_BTN)
                        .fillMaxWidth()
                        .heightIn(min = 48.dp),
                ) {
                    Text(
                        text = if (state.isSubmitting) {
                            guildString(R.string.new_thread_creating)
                        } else {
                            guildString(L10nR.string.thread__new__create)
                        },
                        style = GuildTheme.typography.label,
                    )
                }
            }
        }
    }
}
