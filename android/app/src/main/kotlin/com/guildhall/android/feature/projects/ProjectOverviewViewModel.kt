package com.guildhall.android.feature.projects

import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.model.WindowStatusState
import com.guildhall.v1.GetOverviewResponse
import com.guildhall.v1.Lock
import com.guildhall.v1.ThreadVisibility
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update

enum class ProjectOverviewThreadFilter {
    ALL,
    ACTIVE,
    WAITING,
    MINE,
    PRIVATE,
}

data class GuildYamlSummaryModel(
    val defaultBranch: String = "main",
    val defaultBackend: String = "hermes",
    val stage: String = "",
    val repositoryIds: List<String> = emptyList(),
    val feishuSynced: Boolean = false,
    val departmentId: String = "",
)

data class ProjectBranchLockItem(
    val id: String,
    val resource: String,
    val holderTurnId: String,
    val holderThreadId: String,
    val holderMemberName: String,
    val fencingToken: Long,
    val expired: Boolean = false,
)

data class ProjectPullRequestItem(
    val id: String,
    val threadId: String,
    val target: String,
    val state: String,
    val result: String,
    val updatedAt: Long,
)

interface ProjectOverviewGateway {
    suspend fun getOverview(projectId: String): GetOverviewResponse
    suspend fun listLocks(): List<Lock>
}

data class ProjectOverviewUiState(
    val projectId: String = "",
    val project: ProjectRecord? = null,
    val guildYaml: GuildYamlSummaryModel = GuildYamlSummaryModel(),
    val effectiveRoleSlug: String = "member",
    val threadFilter: ProjectOverviewThreadFilter = ProjectOverviewThreadFilter.ALL,
    val visibleThreads: List<ThreadRecord> = emptyList(),
    val filteredThreads: List<ThreadRecord> = emptyList(),
    val activeLocks: List<ProjectBranchLockItem> = emptyList(),
    val recentBuilds: List<BuildJobRecord> = emptyList(),
    val openPrs: List<ProjectPullRequestItem> = emptyList(),
    val budgetCapMicro: Long? = null, // null == Unlimited (R50)
    val spendMicro: Long = 0L,
    val memberCount: Int = 0,
    val windowStatus: WindowStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val nowMs: Long = 0L,
    val isLoading: Boolean = false,
    val errorMessage: String? = null,
)

/**
 * MVVM ViewModel for P04 Project overview (Dev Plan §10.4, §22 WP-211; Master Plan R25, R29, R50, D2).
 * Exposes project header, `guild.yaml` summary, effective role badge, filterable threads
 * (All / Active / Waiting / Mine / Private), active branch locks, recent builds, and open PRs.
 */
class ProjectOverviewViewModel(
    val projectId: String,
    private val gateway: ProjectOverviewGateway? = null,
    private val clock: GuildClock = SystemGuildClock,
) {
    private var projectRecord: ProjectRecord? = null
    private var currentMember: MemberRecord? = null
    private var rawThreads: List<ThreadRecord> = emptyList()
    private var rawJobs: List<BuildJobRecord> = emptyList()
    private var rawLocks: List<ProjectBranchLockItem> = emptyList()
    private var rawPrs: List<ProjectPullRequestItem> = emptyList()
    private var hubStatus: HubStatusState? = null
    private var queueManualWindow: ManualWindowState? = null
    private var budgetCapMicro: Long? = null
    private var spendMicro: Long = 0L
    private var memberCount: Int = 0
    private var selectedFilter: ProjectOverviewThreadFilter = ProjectOverviewThreadFilter.ALL

    private val _uiState = MutableStateFlow(
        ProjectOverviewUiState(projectId = projectId, nowMs = clock.nowMs()),
    )
    val uiState: StateFlow<ProjectOverviewUiState> = _uiState.asStateFlow()

    fun updateSources(
        project: ProjectRecord?,
        member: MemberRecord?,
        threads: List<ThreadRecord>,
        jobs: List<BuildJobRecord>,
        locks: List<ProjectBranchLockItem> = rawLocks,
        pullRequests: List<ProjectPullRequestItem> = rawPrs,
        sideEffects: List<SideEffectRecord> = emptyList(),
        hubStatus: HubStatusState? = this.hubStatus,
        queueManualWindow: ManualWindowState? = this.queueManualWindow,
        budgetCapMicro: Long? = this.budgetCapMicro,
        spendMicro: Long = this.spendMicro,
        memberCount: Int = this.memberCount,
        nowMs: Long = clock.nowMs(),
    ) {
        projectRecord = project
        currentMember = member
        rawThreads = threads.filter { it.projectId == projectId }
        rawJobs = jobs.filter { it.projectId == projectId }
        rawLocks = locks
        this.hubStatus = hubStatus
        this.queueManualWindow = queueManualWindow
        this.budgetCapMicro = budgetCapMicro
        this.spendMicro = spendMicro
        this.memberCount = memberCount

        val derivedPrs = if (pullRequests.isNotEmpty()) {
            pullRequests
        } else {
            val threadIds = rawThreads.map { it.id }.toSet()
            sideEffects
                .filter { se -> se.kind.contains("pr", ignoreCase = true) && threadIds.contains(se.threadId) }
                .map { se ->
                    ProjectPullRequestItem(
                        id = se.id,
                        threadId = se.threadId,
                        target = se.target,
                        state = se.state,
                        result = se.result,
                        updatedAt = se.updatedAt,
                    )
                }
        }
        rawPrs = derivedPrs
        recompute(nowMs)
    }

    fun setThreadFilter(filter: ProjectOverviewThreadFilter) {
        selectedFilter = filter
        recompute(clock.nowMs())
    }

    suspend fun refreshFromHub() {
        val gw = gateway ?: return
        _uiState.update { it.copy(isLoading = true, errorMessage = null) }
        try {
            val overview = gw.getOverview(projectId)
            if (overview.hasProject()) {
                val p = overview.project
                projectRecord = ProjectRecord(
                    id = p.id,
                    organizationId = p.organizationId,
                    name = p.name,
                    stage = p.stage,
                    defaultBackend = p.defaultBackend,
                    feishuGroupId = p.feishuGroupId,
                    feishuBaseApp = p.feishuBaseApp,
                    repositoryIds = p.repositoryIdsList.toList(),
                    createdAt = p.createdAt,
                    version = p.version,
                    departmentId = p.departmentId,
                )
            }
            spendMicro = overview.spendMicro
            budgetCapMicro = if (overview.hasCapMicro()) overview.capMicro else null
            memberCount = overview.membersCount

            val locks = runCatching { gw.listLocks() }.getOrDefault(emptyList())
            val projectThreadIds = rawThreads.map { it.id }.toSet()
            val projectRepos = projectRecord?.repositoryIds.orEmpty().toSet()
            rawLocks = locks
                .filter { lock ->
                    projectThreadIds.contains(lock.holderThreadId) ||
                        projectRepos.any { repo -> lock.resource.contains(repo, ignoreCase = true) } ||
                        lock.resource.contains(projectId, ignoreCase = true)
                }
                .map { lock ->
                    ProjectBranchLockItem(
                        id = "${lock.resource}:${lock.fencingToken}",
                        resource = lock.resource,
                        holderTurnId = lock.holderTurnId,
                        holderThreadId = lock.holderThreadId,
                        holderMemberName = if (lock.hasHolderMember()) lock.holderMember.name else lock.holderTurnId,
                        fencingToken = lock.fencingToken,
                        expired = lock.expired,
                    )
                }
            _uiState.update { it.copy(isLoading = false, errorMessage = null) }
            recompute(clock.nowMs())
        } catch (t: Throwable) {
            _uiState.update {
                it.copy(isLoading = false, errorMessage = t.message ?: "Failed to load project overview")
            }
        }
    }

    private fun recompute(nowMs: Long) {
        val memberId = currentMember?.id.orEmpty()
        val visibleThreads = V6BuildQueuePresentation.filterVisibleThreads(rawThreads, memberId)
            .sortedWith(compareByDescending<ThreadRecord> { it.updatedAt }.thenBy { it.id })

        val filtered = visibleThreads.filter { thread ->
            when (selectedFilter) {
                ProjectOverviewThreadFilter.ALL -> true
                ProjectOverviewThreadFilter.ACTIVE -> V6BuildQueuePresentation.isActiveThreadStatus(thread.status)
                ProjectOverviewThreadFilter.WAITING -> V6BuildQueuePresentation.isWaitingThreadStatus(thread.status)
                ProjectOverviewThreadFilter.MINE -> memberId.isEmpty() || thread.creatorId == memberId
                ProjectOverviewThreadFilter.PRIVATE -> thread.visibility == ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
            }
        }

        val proj = projectRecord
        val inferredBranch = visibleThreads.firstOrNull { it.branch.isNotBlank() }?.branch ?: "main"
        val guildYaml = GuildYamlSummaryModel(
            defaultBranch = inferredBranch,
            defaultBackend = proj?.defaultBackend?.takeIf { it.isNotBlank() } ?: "hermes",
            stage = proj?.stage.orEmpty(),
            repositoryIds = proj?.repositoryIds.orEmpty(),
            feishuSynced = !proj?.feishuGroupId.isNullOrBlank() || !proj?.feishuBaseApp.isNullOrBlank(),
            departmentId = proj?.departmentId.orEmpty(),
        )

        val roleSlug = V6BuildQueuePresentation.resolveEffectiveRoleSlug(
            member = currentMember,
            projectId = projectId,
            departmentId = proj?.departmentId,
        )

        val recentBuilds = rawJobs.sortedWith(
            compareByDescending<BuildJobRecord> { V6BuildQueuePresentation.isActiveJobState(it.state) }
                .thenByDescending { it.enqueuedAt }
                .thenBy { it.id },
        )

        _uiState.update {
            it.copy(
                projectId = projectId,
                project = proj,
                guildYaml = guildYaml,
                effectiveRoleSlug = roleSlug,
                threadFilter = selectedFilter,
                visibleThreads = visibleThreads,
                filteredThreads = filtered,
                activeLocks = rawLocks,
                recentBuilds = recentBuilds,
                openPrs = rawPrs,
                budgetCapMicro = budgetCapMicro,
                spendMicro = spendMicro,
                memberCount = memberCount,
                windowStatus = hubStatus?.window,
                queueManualWindow = queueManualWindow,
                nowMs = nowMs,
            )
        }
    }
}
