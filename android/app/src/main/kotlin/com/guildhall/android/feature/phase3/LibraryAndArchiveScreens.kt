package com.guildhall.android.feature.phase3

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
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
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
import com.guildhall.core.l10n.guildString
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_LIBRARY_SCREEN = "p13_library_screen"
const val TEST_TAG_STAGE_ARCHIVE_SCREEN = "p26_stage_archive_screen"

// ---------- P13 Library (templates + P12 prompt stats) ----------

enum class LibraryTab { PROMPTS, AGENTS, SKILLS }

data class LibraryAgentUiItem(
    val id: String,
    val name: String,
    val backend: String,
    val role: String,
    val description: String,
    val available: Boolean = true,
)

data class LibrarySkillUiItem(
    val id: String,
    val name: String,
    val description: String,
    val source: String,
)

data class LibraryPromptUiItem(
    val id: String,
    val text: String,
    val reuseCount: Int,
    val successRatePercent: Int,
    val starredCount: Int = 1,
)

data class LibraryUiState(
    val agents: List<LibraryAgentUiItem> = emptyList(),
    val skills: List<LibrarySkillUiItem> = emptyList(),
    val prompts: List<LibraryPromptUiItem> = emptyList(),
)

/**
 * P13 Library (Dev Plan §14.1, §22 WP-308):
 * - Prompt templates with P12 prompt reuse and success rate statistics
 * - Agent profiles and project skills
 */
@Composable
fun LibraryScreen(
    state: LibraryUiState,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var activeTab by rememberSaveable { mutableStateOf(LibraryTab.PROMPTS) }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_LIBRARY_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p13_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p13_tabs") {
            Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                FilterChip(
                    selected = activeTab == LibraryTab.PROMPTS,
                    onClick = { activeTab = LibraryTab.PROMPTS },
                    label = { Text(guildString(R.string.library_tab_prompts)) },
                )
                FilterChip(
                    selected = activeTab == LibraryTab.AGENTS,
                    onClick = { activeTab = LibraryTab.AGENTS },
                    label = { Text(guildString(R.string.library_tab_agents)) },
                )
                FilterChip(
                    selected = activeTab == LibraryTab.SKILLS,
                    onClick = { activeTab = LibraryTab.SKILLS },
                    label = { Text(guildString(R.string.library_tab_skills)) },
                )
            }
        }

        when (activeTab) {
            LibraryTab.PROMPTS -> {
                if (state.prompts.isEmpty()) {
                    item(key = "p13_prompts_empty") {
                        GuildEmptyState(message = guildString(L10nR.string.library__empty), icon = GuildIcon.LIBRARY)
                    }
                } else {
                    items(items = state.prompts, key = { "pr_${it.id}" }) { prompt ->
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Text(text = prompt.text, style = GuildTheme.typography.bodyCompact, color = colors.textPrimary)
                            Spacer(modifier = Modifier.height(GuildSpacing.S2))
                            GuildStatusPill(
                                label = guildString(R.string.library_prompt_stats, prompt.reuseCount, prompt.successRatePercent),
                                tone = GuildBadgeTone.SUCCESS,
                                icon = GuildIcon.AI_SPARKLE,
                            )
                        }
                    }
                }
            }

            LibraryTab.AGENTS -> {
                items(items = state.agents, key = { "ag_${it.id}" }) { agent ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(text = agent.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                            GuildStatusPill(label = "${agent.backend} · ${agent.role}", tone = GuildBadgeTone.AI)
                        }
                        if (agent.description.isNotBlank()) {
                            Spacer(modifier = Modifier.height(GuildSpacing.S1))
                            Text(text = agent.description, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                        }
                    }
                }
            }

            LibraryTab.SKILLS -> {
                items(items = state.skills, key = { "sk_${it.id}" }) { skill ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Text(text = skill.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                        Text(text = skill.description, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                    }
                }
            }
        }
    }
}

// ---------- P26 Stage archive ----------

data class StageDocumentUiItem(
    val id: String,
    val name: String,
    val required: Boolean,
    val waivedBy: String = "",
)

data class StageArchiveItemUi(
    val projectId: String,
    val stageName: String,
    val isClosed: Boolean,
    val snapshotSha256: String = "",
    val archiveCommitSha: String = "",
    val remoteLagging: Boolean = false,
    val releaseNotesMarkdown: String = "",
    val documents: List<StageDocumentUiItem> = emptyList(),
)

data class StageArchiveUiState(
    val projectName: String = "",
    val stages: List<StageArchiveItemUi> = emptyList(),
)

/**
 * P26 Stage archive (Dev Plan §14.1, §22 WP-308):
 * - Archived and open stages with verified SHA-256 snapshot badge
 * - Archive remote push / lag status (`archive_commit` vs lagging warning)
 * - P6 release notes and stage documents + Export to Feishu Doc action
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun StageArchiveScreen(
    state: StageArchiveUiState,
    onExportToFeishuDoc: (projectId: String, stageName: String) -> Unit = { _, _ -> },
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_STAGE_ARCHIVE_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p26_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        if (state.stages.isEmpty()) {
            item(key = "p26_empty") {
                GuildEmptyState(message = guildString(L10nR.string.archive__empty), icon = GuildIcon.ARCHIVE)
            }
        } else {
            items(items = state.stages, key = { "stg_${it.projectId}_${it.stageName}" }) { stg ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(text = stg.stageName, style = GuildTheme.typography.title, color = colors.textPrimary)
                        GuildStatusPill(
                            label = if (stg.isClosed) guildString(R.string.archive_stage_closed) else guildString(R.string.archive_stage_open),
                            tone = if (stg.isClosed) GuildBadgeTone.SUCCESS else GuildBadgeTone.INFO,
                            icon = GuildIcon.ARCHIVE,
                        )
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                    ) {
                        if (stg.snapshotSha256.isNotBlank()) {
                            GuildStatusPill(
                                label = guildString(R.string.archive_snapshot_verified, stg.snapshotSha256.take(12)),
                                tone = GuildBadgeTone.SUCCESS,
                                icon = GuildIcon.CHECK_CIRCLE,
                            )
                        }
                        if (stg.remoteLagging) {
                            GuildStatusPill(
                                label = guildString(R.string.archive_remote_lagging),
                                tone = GuildBadgeTone.WARNING,
                                icon = GuildIcon.ALERT_WARNING,
                            )
                        } else if (stg.archiveCommitSha.isNotBlank()) {
                            GuildStatusPill(
                                label = guildString(R.string.archive_remote_pushed, stg.archiveCommitSha.take(7)),
                                tone = GuildBadgeTone.INFO,
                                icon = GuildIcon.BACKUP,
                            )
                        }
                    }

                    if (stg.documents.isNotEmpty()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Text(
                            text = guildString(R.string.archive_documents_title),
                            style = GuildTheme.typography.label,
                            color = colors.textSecondary,
                        )
                        for (doc in stg.documents) {
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                horizontalArrangement = Arrangement.SpaceBetween,
                            ) {
                                Text(text = "• ${doc.name}", style = GuildTheme.typography.bodyCompact, color = colors.textPrimary)
                                if (doc.waivedBy.isNotBlank()) {
                                    Text(
                                        text = guildString(R.string.archive_doc_waived, doc.waivedBy),
                                        style = GuildTheme.typography.caption,
                                        color = colors.textMuted,
                                    )
                                }
                            }
                        }
                    }

                    if (stg.releaseNotesMarkdown.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Text(
                            text = guildString(R.string.archive_release_notes_title),
                            style = GuildTheme.typography.label,
                            color = colors.textSecondary,
                        )
                        Text(
                            text = stg.releaseNotesMarkdown,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textPrimary,
                        )
                    }

                    Spacer(modifier = Modifier.height(GuildSpacing.S2))
                    OutlinedButton(
                        onClick = { onExportToFeishuDoc(stg.projectId, stg.stageName) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(L10nR.string.archive__export_feishu), style = GuildTheme.typography.label)
                    }
                }
            }
        }
    }
}
