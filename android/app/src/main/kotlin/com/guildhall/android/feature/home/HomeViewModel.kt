package com.guildhall.android.feature.home

import com.guildhall.android.feature.common.MemoryPressureModel
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.android.feature.common.WindowBannerModel
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.BuildqState
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.MeState
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.model.WindowStatusState
import com.guildhall.v1.SignOffState
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.ThreadVisibility
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import java.time.ZoneId

enum class HomeThreadFilter {
    ALL,
    SHARED,
    PRIVATE,
}

data class HomeUiState(
    val memberId: String = "",
    val memberName: String = "",
    val myJobs: List<BuildJobRecord> = emptyList(),
    val visibleThreads: List<ThreadRecord> = emptyList(),
    val filteredThreads: List<ThreadRecord> = emptyList(),
    val threadFilter: HomeThreadFilter = HomeThreadFilter.ALL,
    val pendingSignoffs: List<SignOffRequestRecord> = emptyList(),
    val projectNamesById: Map<String, String> = emptyMap(),
    val windowStatus: WindowStatusState? = null,
    val queueManualWindow: ManualWindowState? = null,
    val windowBanner: WindowBannerModel? = null,
    val memoryPressure: MemoryPressureModel? = null,
    val nowMs: Long = 0L,
    val isRefreshing: Boolean = false,
    val errorMessage: String? = null,
)

/**
 * MVVM ViewModel for P02 Home (Dev Plan §4.7, §10.2, §19.19, WP-204/WP-211).
 * Combines live `buildq`, `me`, and `hub` reducer states into a single immutable [HomeUiState]:
 * - "My jobs" strip with state, queue position, route (`hub`/`node:`/`cloud:`/`heavy_window`),
 *   nullable ETA (`etaAt != null` only), dynamic window banner (`{start}`, `{end}`, `{countdown}`),
 *   and manual "Run heavy jobs now" attribution.
 * - Strict D2 private-thread isolation (never exposes another member's private thread).
 */
class HomeViewModel(
    private val clock: GuildClock = SystemGuildClock,
    private val zoneId: ZoneId = ZoneId.systemDefault(),
) {
    private var latestMe: MeState = MeState()
    private var latestBuildq: BuildqState = BuildqState()
    private var latestHubStatus: HubStatusState? = null
    private var latestProjects: List<ProjectRecord> = emptyList()
    private var latestThreads: List<ThreadRecord> = emptyList()
    private var latestJobs: List<BuildJobRecord> = emptyList()
    private var latestLocale: GuildLocale = GuildLocale.EN
    private var selectedFilter: HomeThreadFilter = HomeThreadFilter.ALL

    private val _uiState = MutableStateFlow(HomeUiState(nowMs = clock.nowMs()))
    val uiState: StateFlow<HomeUiState> = _uiState.asStateFlow()

    fun updateSources(
        meState: MeState = latestMe,
        buildqState: BuildqState = latestBuildq,
        hubStatus: HubStatusState? = latestHubStatus,
        projects: List<ProjectRecord> = latestProjects,
        threads: List<ThreadRecord> = latestThreads,
        jobs: List<BuildJobRecord> = latestJobs,
        locale: GuildLocale = latestLocale,
        nowMs: Long = clock.nowMs(),
    ) {
        latestMe = meState
        latestBuildq = buildqState
        latestHubStatus = hubStatus
        latestProjects = projects
        latestThreads = threads
        latestJobs = jobs
        latestLocale = locale
        recompute(nowMs)
    }

    fun setThreadFilter(filter: HomeThreadFilter) {
        selectedFilter = filter
        recompute(clock.nowMs())
    }

    fun tick(nowMs: Long = clock.nowMs()) {
        recompute(nowMs)
    }

    private fun recompute(nowMs: Long) {
        val memberId = latestMe.member?.id.orEmpty()
        val memberName = latestMe.member?.name.orEmpty()
        val projectNames = latestProjects.associate { it.id to it.name.ifBlank { it.id } }

        // Merge jobs from `buildq`, `me.myJobs`, and shell jobs list; prefer `buildq` live position/ETA.
        val jobsById = LinkedHashMap<String, BuildJobRecord>()
        for (j in latestJobs) jobsById[j.id] = j
        for (j in latestMe.myJobs) jobsById[j.id] = j
        for (j in latestBuildq.jobs) jobsById[j.id] = j

        val myJobs = jobsById.values
            .filter { job ->
                memberId.isEmpty() ||
                    job.initiatorId.isEmpty() ||
                    job.initiatorId == memberId ||
                    latestMe.myJobs.any { it.id == job.id }
            }
            .sortedWith(
                compareByDescending<BuildJobRecord> { V6BuildQueuePresentation.isActiveJobState(it.state) }
                    .thenBy { if (it.position > 0) it.position else Int.MAX_VALUE }
                    .thenByDescending { it.enqueuedAt }
                    .thenBy { it.id },
            )

        // Merge threads from `me.myThreads` and shell/project threads; enforce strict D2 private isolation.
        val threadsById = LinkedHashMap<String, ThreadRecord>()
        for (t in latestThreads) threadsById[t.id] = t
        for (t in latestMe.myThreads) threadsById[t.id] = t

        val visibleThreads = V6BuildQueuePresentation.filterVisibleThreads(
            threads = threadsById.values.toList(),
            currentMemberId = memberId,
        ).sortedWith(compareByDescending<ThreadRecord> { it.updatedAt }.thenBy { it.id })

        val filteredThreads = visibleThreads.filter { thread ->
            when (selectedFilter) {
                HomeThreadFilter.ALL -> true
                HomeThreadFilter.SHARED -> thread.visibility != ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
                HomeThreadFilter.PRIVATE -> thread.visibility == ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
            }
        }

        val hasWaitingCodingTurn = visibleThreads.any {
            it.status == ThreadStatus.THREAD_STATUS_WAITING.name &&
                (it.waitingReason == "exclusive_window" || it.waitingReason == "heavy_window")
        }
        val hasQueuedHeavyJob = myJobs.any {
            V6BuildQueuePresentation.isQueuedOrHeldState(it.state) &&
                V6BuildQueuePresentation.isHeavyJob(it)
        }

        val queueManualWindow = latestBuildq.status?.manualWindow
            ?: myJobs.firstNotNullOfOrNull { it.manualWindow }

        val windowBanner = V6BuildQueuePresentation.resolveWindowBanner(
            hubStatus = latestHubStatus,
            hasWaitingCodingTurn = hasWaitingCodingTurn,
            hasQueuedHeavyJob = hasQueuedHeavyJob,
            queueManualWindow = queueManualWindow,
            nowMs = nowMs,
            locale = latestLocale,
            zoneId = zoneId,
        )

        val memoryPressure = V6BuildQueuePresentation.resolveMemoryPressure(latestHubStatus)

        val pendingSignoffs = latestMe.signoffCards.filter {
            it.state == SignOffState.SIGN_OFF_STATE_PENDING.name || it.state.isBlank()
        }

        _uiState.update {
            it.copy(
                memberId = memberId,
                memberName = memberName,
                myJobs = myJobs,
                visibleThreads = visibleThreads,
                filteredThreads = filteredThreads,
                threadFilter = selectedFilter,
                pendingSignoffs = pendingSignoffs,
                projectNamesById = projectNames,
                windowStatus = latestHubStatus?.window,
                queueManualWindow = queueManualWindow,
                windowBanner = windowBanner,
                memoryPressure = memoryPressure,
                nowMs = nowMs,
            )
        }
    }
}
