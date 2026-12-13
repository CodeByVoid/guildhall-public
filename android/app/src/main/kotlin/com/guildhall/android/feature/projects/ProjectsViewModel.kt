package com.guildhall.android.feature.projects

import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.ThreadRecord
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import java.util.Locale

enum class ProjectStatusFilter {
    ALL,
    ACTIVE,
    ARCHIVED,
}

data class ProjectCardItem(
    val project: ProjectRecord,
    val repoCount: Int,
    val threadCount: Int,
    val buildCount: Int,
    val openPrCount: Int,
    val isArchived: Boolean,
)

data class ProjectsUiState(
    val searchQuery: String = "",
    val statusFilter: ProjectStatusFilter = ProjectStatusFilter.ALL,
    val selectedDepartmentId: String? = null,
    val availableDepartments: List<String> = emptyList(),
    val items: List<ProjectCardItem> = emptyList(),
    val totalProjectsCount: Int = 0,
)

/**
 * MVVM ViewModel for P03 Projects (Dev Plan §10.2, §10.4, WP-211).
 * Provides search, status/department filters, and repo/thread/build/PR badge counters per project.
 */
class ProjectsViewModel {
    private var allProjects: List<ProjectRecord> = emptyList()
    private var allThreads: List<ThreadRecord> = emptyList()
    private var allJobs: List<BuildJobRecord> = emptyList()
    private var allPrCounts: Map<String, Int> = emptyMap()
    private var currentMemberId: String = ""

    private var searchQuery: String = ""
    private var statusFilter: ProjectStatusFilter = ProjectStatusFilter.ALL
    private var selectedDepartmentId: String? = null

    private val _uiState = MutableStateFlow(ProjectsUiState())
    val uiState: StateFlow<ProjectsUiState> = _uiState.asStateFlow()

    fun updateSources(
        projects: List<ProjectRecord>,
        threads: List<ThreadRecord> = emptyList(),
        jobs: List<BuildJobRecord> = emptyList(),
        openPrCountsByProject: Map<String, Int> = emptyMap(),
        sideEffects: List<SideEffectRecord> = emptyList(),
        currentMemberId: String = "",
    ) {
        allProjects = projects
        allThreads = threads
        allJobs = jobs
        this.currentMemberId = currentMemberId

        val derivedPrs = HashMap<String, Int>(openPrCountsByProject)
        if (sideEffects.isNotEmpty()) {
            val threadToProject = threads.associate { it.id to it.projectId }
            for (se in sideEffects) {
                if (se.kind.contains("pr", ignoreCase = true)) {
                    val pid = threadToProject[se.threadId] ?: continue
                    derivedPrs[pid] = (derivedPrs[pid] ?: 0) + 1
                }
            }
        }
        allPrCounts = derivedPrs
        recompute()
    }

    fun setSearchQuery(query: String) {
        searchQuery = query
        recompute()
    }

    fun setStatusFilter(filter: ProjectStatusFilter) {
        statusFilter = filter
        recompute()
    }

    fun setDepartmentFilter(departmentId: String?) {
        selectedDepartmentId = departmentId?.takeIf { it.isNotBlank() }
        recompute()
    }

    private fun recompute() {
        val visibleThreads = V6BuildQueuePresentation.filterVisibleThreads(allThreads, currentMemberId)
        val threadsByProject = visibleThreads.groupBy { it.projectId }
        val jobsByProject = allJobs.groupBy { it.projectId }

        val departments = allProjects
            .map { it.departmentId.trim() }
            .filter { it.isNotEmpty() }
            .distinct()
            .sorted()

        val q = searchQuery.trim().lowercase(Locale.ROOT)
        val cards = allProjects
            .map { proj ->
                val archived = proj.stage.equals("archived", ignoreCase = true) ||
                    proj.stage.equals("retired", ignoreCase = true)
                ProjectCardItem(
                    project = proj,
                    repoCount = proj.repositoryIds.size,
                    threadCount = threadsByProject[proj.id]?.size ?: 0,
                    buildCount = jobsByProject[proj.id]?.size ?: 0,
                    openPrCount = allPrCounts[proj.id] ?: 0,
                    isArchived = archived,
                )
            }
            .filter { item ->
                val matchesStatus = when (statusFilter) {
                    ProjectStatusFilter.ALL -> true
                    ProjectStatusFilter.ACTIVE -> !item.isArchived
                    ProjectStatusFilter.ARCHIVED -> item.isArchived
                }
                val matchesDept = selectedDepartmentId == null ||
                    item.project.departmentId.equals(selectedDepartmentId, ignoreCase = true)
                val matchesQuery = q.isEmpty() ||
                    item.project.name.lowercase(Locale.ROOT).contains(q) ||
                    item.project.id.lowercase(Locale.ROOT).contains(q) ||
                    item.project.stage.lowercase(Locale.ROOT).contains(q) ||
                    item.project.departmentId.lowercase(Locale.ROOT).contains(q) ||
                    item.project.repositoryIds.any { it.lowercase(Locale.ROOT).contains(q) }
                matchesStatus && matchesDept && matchesQuery
            }
            .sortedWith(compareBy<ProjectCardItem> { it.isArchived }.thenBy { it.project.name.lowercase(Locale.ROOT) })

        _uiState.update {
            ProjectsUiState(
                searchQuery = searchQuery,
                statusFilter = statusFilter,
                selectedDepartmentId = selectedDepartmentId,
                availableDepartments = departments,
                items = cards,
                totalProjectsCount = allProjects.size,
            )
        }
    }
}
