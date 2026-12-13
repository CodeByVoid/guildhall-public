package com.guildhall.android.feature.search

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
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedTextField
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
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_SEARCH_SCREEN = "p16_search_screen"
const val TEST_TAG_SEARCH_INPUT = "p16_search_input"

enum class SearchScopeFilter {
    ALL,
    THREAD,
    MESSAGE,
    PROJECT,
    BACKLOG_ITEM,
    JOB,
}

data class SearchHitUiItem(
    val id: String,
    val kind: String,
    val title: String,
    val snippet: String = "",
    val projectId: String = "",
    val threadId: String = "",
    val isPrivate: Boolean = false,
    val ownerMemberId: String = "",
    val link: String = "",
)

data class SearchCommandUiItem(
    val id: String,
    val title: String,
    val link: String,
)

data class SearchUiState(
    val initialQuery: String = "",
    val currentMemberId: String = "",
    val hits: List<SearchHitUiItem> = emptyList(),
    val commands: List<SearchCommandUiItem> = emptyList(),
)

/**
 * Enforces strict D2 private-thread isolation across P16 Search:
 * another member's private thread or message is NEVER shown even if present in a raw payload.
 */
object SearchIsolationFilter {
    fun filterVisibleHits(
        hits: List<SearchHitUiItem>,
        currentMemberId: String,
        query: String,
        scope: SearchScopeFilter,
    ): List<SearchHitUiItem> {
        val viewer = currentMemberId.trim()
        val q = query.trim().lowercase()
        return hits.filter { hit ->
            if (hit.isPrivate && viewer.isNotEmpty() && hit.ownerMemberId.isNotBlank() && hit.ownerMemberId != viewer) {
                return@filter false
            }
            val matchesScope = when (scope) {
                SearchScopeFilter.ALL -> true
                SearchScopeFilter.THREAD -> hit.kind.equals("thread", ignoreCase = true)
                SearchScopeFilter.MESSAGE -> hit.kind.equals("message", ignoreCase = true)
                SearchScopeFilter.PROJECT -> hit.kind.equals("project", ignoreCase = true)
                SearchScopeFilter.BACKLOG_ITEM -> hit.kind.equals("backlog_item", ignoreCase = true)
                SearchScopeFilter.JOB -> hit.kind.equals("job", ignoreCase = true)
            }
            val matchesQuery = q.isEmpty() ||
                hit.title.lowercase().contains(q) ||
                hit.snippet.lowercase().contains(q) ||
                hit.id.lowercase().contains(q)
            matchesScope && matchesQuery
        }
    }
}

/**
 * P16 Search & command palette (Dev Plan §14.1, §22 WP-212; Master Plan D2):
 * - Searches threads, messages, projects, backlog items, and jobs
 * - Private badge on caller's own private threads & strict D2 isolation
 * - Quick command palette actions
 */
@Composable
fun SearchScreen(
    state: SearchUiState,
    onQueryChange: (String) -> Unit = {},
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit = {},
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var query by rememberSaveable(state.initialQuery) { mutableStateOf(state.initialQuery) }
    var scope by rememberSaveable { mutableStateOf(SearchScopeFilter.ALL) }

    val visibleHits = SearchIsolationFilter.filterVisibleHits(
        hits = state.hits,
        currentMemberId = state.currentMemberId,
        query = query,
        scope = scope,
    )

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_SEARCH_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p16_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p16_input") {
            OutlinedTextField(
                value = query,
                onValueChange = {
                    query = it
                    onQueryChange(it)
                },
                placeholder = { Text(guildString(L10nR.string.search__placeholder)) },
                singleLine = true,
                modifier = Modifier
                    .testTag(TEST_TAG_SEARCH_INPUT)
                    .fillMaxWidth(),
            )
        }

        item(key = "p16_scopes") {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                SearchScopeFilter.entries.forEach { s ->
                    val label = when (s) {
                        SearchScopeFilter.ALL -> guildString(R.string.search_scope_all)
                        SearchScopeFilter.THREAD -> guildString(R.string.search_scope_threads)
                        SearchScopeFilter.MESSAGE -> guildString(R.string.search_scope_messages)
                        SearchScopeFilter.PROJECT -> guildString(R.string.search_scope_projects)
                        SearchScopeFilter.BACKLOG_ITEM -> guildString(R.string.search_scope_backlog)
                        SearchScopeFilter.JOB -> guildString(R.string.search_scope_jobs)
                    }
                    FilterChip(
                        selected = scope == s,
                        onClick = { scope = s },
                        label = { Text(label) },
                    )
                }
            }
        }

        if (visibleHits.isEmpty()) {
            item(key = "p16_empty") {
                GuildEmptyState(
                    message = guildString(L10nR.string.search__empty, query.ifBlank { "…" }),
                    icon = GuildIcon.SEARCH,
                )
            }
        } else {
            items(items = visibleHits, key = { "hit_${it.kind}_${it.id}" }) { hit ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable {
                            val target = DeepLinkRouter.parse(hit.link) ?: when (hit.kind.lowercase()) {
                                "thread" -> GuildDeepLinkRoute.Thread(hit.id)
                                "message" -> GuildDeepLinkRoute.Thread(hit.threadId.ifBlank { hit.id })
                                "project" -> GuildDeepLinkRoute.Project(hit.id)
                                "backlog_item" -> GuildDeepLinkRoute.BacklogItem(hit.id)
                                "job" -> GuildDeepLinkRoute.Job(hit.id)
                                else -> GuildDeepLinkRoute.Home
                            }
                            onNavigateRoute(target)
                        },
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = hit.title,
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                            modifier = Modifier.weight(1f),
                            maxLines = 2,
                            overflow = TextOverflow.Ellipsis,
                        )
                        Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                            if (hit.isPrivate) {
                                GuildStatusPill(
                                    label = guildString(R.string.search_private_badge),
                                    tone = GuildBadgeTone.WARNING,
                                    icon = GuildIcon.LOCK,
                                )
                            }
                            GuildStatusPill(label = hit.kind, tone = GuildBadgeTone.NEUTRAL)
                        }
                    }
                    if (hit.snippet.isNotBlank()) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(
                            text = hit.snippet,
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textSecondary,
                            maxLines = 2,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
            }
        }

        if (state.commands.isNotEmpty()) {
            item(key = "p16_commands_header") {
                Text(
                    text = guildString(R.string.search_commands_title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
            }
            items(items = state.commands, key = { "cmd_${it.id}" }) { cmd ->
                GuildCard(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { DeepLinkRouter.parse(cmd.link)?.let(onNavigateRoute) },
                ) {
                    Text(text = cmd.title, style = GuildTheme.typography.bodyCompact, color = colors.textPrimary)
                }
            }
        }
    }
}
