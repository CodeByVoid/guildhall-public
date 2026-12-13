package com.guildhall.android.feature.projects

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
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import com.guildhall.android.R
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_PROJECTS_SCREEN = "p03_projects_screen"
const val TEST_TAG_PROJECTS_SEARCH = "p03_projects_search"
const val TEST_TAG_PROJECT_CARD_PREFIX = "p03_project_card_"

/**
 * P03 Projects Screen (Dev Plan §10.4, WP-211):
 * - Search input
 * - Status filters (All / Active / Archived) and department filters
 * - Project cards with repository, thread, build, and PR badges
 * - Tap navigates to P04 Project overview
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun ProjectsScreen(
    state: ProjectsUiState,
    onSearchQueryChange: (String) -> Unit,
    onStatusFilterChange: (ProjectStatusFilter) -> Unit,
    onDepartmentFilterChange: (String?) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_PROJECTS_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        item(key = "projects_search", contentType = "search_bar") {
            OutlinedTextField(
                value = state.searchQuery,
                onValueChange = onSearchQueryChange,
                modifier = Modifier
                    .testTag(TEST_TAG_PROJECTS_SEARCH)
                    .fillMaxWidth(),
                shape = GuildRadii.InputShape,
                singleLine = true,
                placeholder = {
                    Text(
                        text = guildString(R.string.projects_search_placeholder),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textMuted,
                    )
                },
                leadingIcon = {
                    GuildIconImage(
                        icon = GuildIcon.SEARCH,
                        contentDescription = guildString(L10nR.string.common__search),
                        modifier = Modifier.size(GuildSpacing.S5),
                        tint = colors.textSecondary,
                    )
                },
            )
        }

        item(key = "projects_status_filters", contentType = "filter_row") {
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                FilterChip(
                    selected = state.statusFilter == ProjectStatusFilter.ALL,
                    onClick = { onStatusFilterChange(ProjectStatusFilter.ALL) },
                    label = { Text(guildString(R.string.projects_filter_status_all), style = GuildTheme.typography.label) },
                )
                FilterChip(
                    selected = state.statusFilter == ProjectStatusFilter.ACTIVE,
                    onClick = { onStatusFilterChange(ProjectStatusFilter.ACTIVE) },
                    label = { Text(guildString(R.string.projects_filter_status_active), style = GuildTheme.typography.label) },
                )
                FilterChip(
                    selected = state.statusFilter == ProjectStatusFilter.ARCHIVED,
                    onClick = { onStatusFilterChange(ProjectStatusFilter.ARCHIVED) },
                    label = { Text(guildString(R.string.projects_filter_status_archived), style = GuildTheme.typography.label) },
                )
            }
        }

        if (state.availableDepartments.isNotEmpty()) {
            item(key = "projects_dept_filters", contentType = "dept_row") {
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    FilterChip(
                        selected = state.selectedDepartmentId == null,
                        onClick = { onDepartmentFilterChange(null) },
                        label = { Text(guildString(R.string.projects_filter_dept_all), style = GuildTheme.typography.label) },
                    )
                    for (dept in state.availableDepartments) {
                        FilterChip(
                            selected = state.selectedDepartmentId == dept,
                            onClick = { onDepartmentFilterChange(dept) },
                            label = { Text(dept, style = GuildTheme.typography.label) },
                        )
                    }
                }
            }
        }

        if (state.items.isEmpty()) {
            item(key = "projects_empty", contentType = "empty_state") {
                val msg = if (state.totalProjectsCount == 0) {
                    guildString(L10nR.string.projects__empty)
                } else {
                    guildString(R.string.projects_no_match)
                }
                GuildEmptyState(
                    message = msg,
                    icon = GuildIcon.PROJECTS,
                )
            }
        } else {
            items(
                items = state.items,
                key = { "proj_${it.project.id}" },
                contentType = { "project_card" },
            ) { item ->
                ProjectListCard(
                    item = item,
                    onClick = { onNavigateRoute(GuildDeepLinkRoute.Project(item.project.id)) },
                )
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ProjectListCard(
    item: ProjectCardItem,
    onClick: () -> Unit,
) {
    val colors = GuildTheme.colors
    val project = item.project

    GuildCard(
        modifier = Modifier
            .testTag("$TEST_TAG_PROJECT_CARD_PREFIX${project.id}")
            .fillMaxWidth()
            .clickable(onClick = onClick),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                Text(
                    text = project.name.ifBlank { project.id },
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                if (project.departmentId.isNotBlank() || project.defaultBackend.isNotBlank()) {
                    val subtitle = listOfNotNull(
                        project.departmentId.takeIf { it.isNotBlank() },
                        project.defaultBackend.takeIf { it.isNotBlank() },
                    ).joinToString(" · ")
                    Text(
                        text = subtitle,
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            if (project.stage.isNotBlank()) {
                Spacer(modifier = Modifier.size(GuildSpacing.S2))
                GuildStatusPill(
                    label = project.stage,
                    tone = if (item.isArchived) GuildBadgeTone.NEUTRAL else GuildBadgeTone.INFO,
                    icon = GuildIcon.PROJECTS,
                )
            }
        }

        Spacer(modifier = Modifier.height(GuildSpacing.S2))

        FlowRow(
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
        ) {
            GuildStatusPill(
                label = guildString(R.string.projects_badge_repos, item.repoCount),
                tone = GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.LIBRARY,
            )
            GuildStatusPill(
                label = guildString(R.string.projects_badge_threads, item.threadCount),
                tone = if (item.threadCount > 0) GuildBadgeTone.INFO else GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.THREAD,
            )
            GuildStatusPill(
                label = guildString(R.string.projects_badge_builds, item.buildCount),
                tone = if (item.buildCount > 0) GuildBadgeTone.AI else GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.BUILD_QUEUE,
            )
            GuildStatusPill(
                label = guildString(R.string.projects_badge_prs, item.openPrCount),
                tone = if (item.openPrCount > 0) GuildBadgeTone.SUCCESS else GuildBadgeTone.NEUTRAL,
                icon = GuildIcon.RUNS,
            )
        }
    }
}
