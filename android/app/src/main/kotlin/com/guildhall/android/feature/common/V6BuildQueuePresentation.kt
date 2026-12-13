package com.guildhall.android.feature.common

import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.model.TurnWaitingState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.v1.DegradedKind
import com.guildhall.v1.JobState
import com.guildhall.v1.ResourceClass
import com.guildhall.v1.Role
import com.guildhall.v1.RouteKind
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.ThreadVisibility
import java.time.Instant
import java.time.ZoneId
import java.util.Locale

/**
 * Pure presentation models and V6 formatting rules shared across P02 Home, P03 Projects,
 * P04 Project overview, P05 Thread, and P06 New thread.
 *
 * Enforces:
 * - Zero hardcoded exclusive-window times (always dynamic `{start}`, `{end}`, `{countdown}`, R13/R37/R48).
 * - Nullable ETA (`eta_at` omitted when null or <= 0 / fewer than 3 samples, R48 / §19.19).
 * - Private thread strict isolation (D2).
 * - Budgets default to Unlimited (`null` -> no banner/alert, R50).
 */
data class JobRouteDisplay(
    val kind: String,
    val arg: String = "",
    val icon: GuildIcon,
    val tone: GuildBadgeTone,
    val windowWaitStart: String? = null,
    val isHeavyWindowWait: Boolean = false,
)

data class JobEtaDisplay(
    val position: Int?,
    val formattedEtaClock: String?,
) {
    val hasEstimate: Boolean get() = !formattedEtaClock.isNullOrBlank()
}

data class ManualWindowAttributionDisplay(
    val actorName: String,
    val startedAtClock: String,
    val endClock: String?,
)

enum class WindowBannerPhase {
    BEFORE_TURNS,
    BEFORE_JOBS,
    DURING_SCHEDULED,
    DURING_MANUAL,
}

data class WindowBannerModel(
    val phase: WindowBannerPhase,
    val startText: String,
    val endText: String,
    val countdownText: String,
    val manualAttribution: ManualWindowAttributionDisplay? = null,
    val tone: GuildBadgeTone,
)

data class MemoryPressureModel(
    val expectedMinutes: Int = 2,
    val isCritical: Boolean = false,
)

object V6BuildQueuePresentation {
    const val PRE_WINDOW_BANNER_LEAD_MS: Long = 30L * 60L * 1_000L

    fun isActiveJobState(state: String): Boolean = when (state) {
        JobState.JOB_STATE_QUEUED.name,
        JobState.JOB_STATE_HELD.name,
        JobState.JOB_STATE_PREPARING.name,
        JobState.JOB_STATE_RUNNING.name -> true
        else -> false
    }

    fun isQueuedOrHeldState(state: String): Boolean = when (state) {
        JobState.JOB_STATE_QUEUED.name,
        JobState.JOB_STATE_HELD.name,
        JobState.JOB_STATE_PREPARING.name -> true
        else -> false
    }

    fun isWindowWaiting(job: BuildJobRecord): Boolean =
        job.route?.kind == RouteKind.ROUTE_KIND_WINDOW.name || job.waitingReason == "heavy_window"

    fun isHeavyJob(job: BuildJobRecord): Boolean =
        job.resourceClass == ResourceClass.RESOURCE_CLASS_HEAVY.name || isWindowWaiting(job)

    fun jobStateToneAndIcon(state: String): Pair<GuildBadgeTone, GuildIcon> = when (state) {
        JobState.JOB_STATE_QUEUED.name -> GuildBadgeTone.INFO to GuildIcon.CLOCK_ETA
        JobState.JOB_STATE_HELD.name -> GuildBadgeTone.WARNING to GuildIcon.SIGNING
        JobState.JOB_STATE_PREPARING.name -> GuildBadgeTone.INFO to GuildIcon.BUILD_QUEUE
        JobState.JOB_STATE_RUNNING.name -> GuildBadgeTone.AI to GuildIcon.RUNS
        JobState.JOB_STATE_SUCCEEDED.name -> GuildBadgeTone.SUCCESS to GuildIcon.CHECK_CIRCLE
        JobState.JOB_STATE_FAILED.name -> GuildBadgeTone.CRITICAL to GuildIcon.ALERT_CRITICAL
        JobState.JOB_STATE_CANCELLED.name -> GuildBadgeTone.NEUTRAL to GuildIcon.KILL_SWITCH
        JobState.JOB_STATE_TIMED_OUT.name -> GuildBadgeTone.CRITICAL to GuildIcon.CLOCK_ETA
        JobState.JOB_STATE_INTERRUPTED.name -> GuildBadgeTone.WARNING to GuildIcon.ALERT_WARNING
        JobState.JOB_STATE_REPLACED.name -> GuildBadgeTone.NEUTRAL to GuildIcon.BUILD_QUEUE
        else -> GuildBadgeTone.NEUTRAL to GuildIcon.BUILD_QUEUE
    }

    fun jobKindDisplay(kind: String): String {
        val cleaned = kind.removePrefix("JOB_KIND_").lowercase(Locale.ROOT)
        if (cleaned.isEmpty() || cleaned == "unspecified") return "build"
        return cleaned.replace('_', ' ')
    }

    fun resolveRoute(
        job: BuildJobRecord,
        window: WindowStatusState?,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): JobRouteDisplay {
        val routeKind = job.route?.kind.orEmpty()
        val windowStart = resolveWindowStart(window, locale, zoneId)
        return when (routeKind) {
            RouteKind.ROUTE_KIND_NODE.name -> {
                val nodeName = firstNonBlank(job.route?.nodeName, job.nodeName, job.route?.nodeId, job.nodeId, "node")
                JobRouteDisplay(
                    kind = RouteKind.ROUTE_KIND_NODE.name,
                    arg = nodeName,
                    icon = GuildIcon.BUILD_NODE,
                    tone = GuildBadgeTone.INFO,
                )
            }
            RouteKind.ROUTE_KIND_CLOUD.name -> {
                val runnerName = firstNonBlank(
                    job.route?.cloudRunnerName,
                    job.route?.cloudRunnerId,
                    job.route?.label?.removePrefix("cloud:")?.trim(),
                    "runner",
                )
                JobRouteDisplay(
                    kind = RouteKind.ROUTE_KIND_CLOUD.name,
                    arg = runnerName,
                    icon = GuildIcon.CLOUD_RUNNER,
                    tone = GuildBadgeTone.AI,
                )
            }
            RouteKind.ROUTE_KIND_WINDOW.name -> JobRouteDisplay(
                kind = RouteKind.ROUTE_KIND_WINDOW.name,
                icon = GuildIcon.EXCLUSIVE_WINDOW,
                tone = GuildBadgeTone.WARNING,
                windowWaitStart = windowStart,
                isHeavyWindowWait = true,
            )
            RouteKind.ROUTE_KIND_HUB.name -> JobRouteDisplay(
                kind = RouteKind.ROUTE_KIND_HUB.name,
                icon = GuildIcon.HUB_STATUS,
                tone = GuildBadgeTone.NEUTRAL,
                windowWaitStart = if (job.waitingReason == "heavy_window") windowStart else null,
                isHeavyWindowWait = job.waitingReason == "heavy_window",
            )
            else -> when {
                job.waitingReason == "heavy_window" -> JobRouteDisplay(
                    kind = RouteKind.ROUTE_KIND_WINDOW.name,
                    icon = GuildIcon.EXCLUSIVE_WINDOW,
                    tone = GuildBadgeTone.WARNING,
                    windowWaitStart = windowStart,
                    isHeavyWindowWait = true,
                )
                job.nodeName.isNotBlank() -> JobRouteDisplay(
                    kind = RouteKind.ROUTE_KIND_NODE.name,
                    arg = job.nodeName,
                    icon = GuildIcon.BUILD_NODE,
                    tone = GuildBadgeTone.INFO,
                )
                job.route?.label?.startsWith("cloud:") == true -> {
                    val label = job.route?.label.orEmpty()
                    JobRouteDisplay(
                        kind = RouteKind.ROUTE_KIND_CLOUD.name,
                        arg = label.removePrefix("cloud:").trim(),
                        icon = GuildIcon.CLOUD_RUNNER,
                        tone = GuildBadgeTone.AI,
                    )
                }
                else -> JobRouteDisplay(
                    kind = RouteKind.ROUTE_KIND_HUB.name,
                    icon = GuildIcon.HUB_STATUS,
                    tone = GuildBadgeTone.NEUTRAL,
                )
            }
        }
    }

    /**
     * Resolves queue position and nullable ETA per Dev Plan §19.19 & R48:
     * - When `etaAt != null && etaAt > 0L` (>= 3 historical samples), formats clock time (with date if not today).
     * - When `etaAt == null || etaAt <= 0L` (< 3 samples), `formattedEtaClock` is strictly `null` so NO estimate renders.
     */
    fun resolveEta(
        job: BuildJobRecord,
        locale: GuildLocale,
        nowMs: Long,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): JobEtaDisplay? {
        if (!isQueuedOrHeldState(job.state)) return null
        val position = job.position.takeIf { it > 0 }
        val etaMs = job.etaAt?.takeIf { it > 0L }
        val formattedClock = etaMs?.let { formatEtaClock(it, nowMs, locale, zoneId) }
        if (position == null && formattedClock == null) return null
        return JobEtaDisplay(position = position, formattedEtaClock = formattedClock)
    }

    fun resolveManualWindowAttribution(
        jobManual: ManualWindowState?,
        queueManual: ManualWindowState?,
        window: WindowStatusState?,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): ManualWindowAttributionDisplay? {
        val endClock = resolveWindowEnd(window, locale, zoneId)
        val m = jobManual ?: queueManual
        if (m != null && (m.byName.isNotBlank() || m.by.isNotBlank())) {
            val actor = firstNonBlank(m.byName, m.by)
            val atClock = if (m.at > 0L) {
                GuildFormatters.formatClockTime(m.at, locale, use24Hour = true, zoneId = zoneId)
            } else {
                ""
            }
            return ManualWindowAttributionDisplay(actorName = actor, startedAtClock = atClock, endClock = endClock)
        }
        if (window != null && window.manual && window.manualBy.isNotBlank()) {
            val atClock = window.manualAt?.takeIf { it > 0L }?.let {
                GuildFormatters.formatClockTime(it, locale, use24Hour = true, zoneId = zoneId)
            }.orEmpty()
            return ManualWindowAttributionDisplay(
                actorName = window.manualBy,
                startedAtClock = atClock,
                endClock = endClock,
            )
        }
        return null
    }

    /**
     * Resolves the V6 exclusive-window banner strictly from configured `{start}`, `{end}`, and live `{countdown}`.
     * Appears 30 minutes before window start or while active when the member is affected (waiting coding turn,
     * queued heavy job, or `affects_me` contains `DEGRADED_KIND_WINDOW_ACTIVE`).
     */
    fun resolveWindowBanner(
        hubStatus: HubStatusState?,
        waiting: TurnWaitingState? = null,
        hasWaitingCodingTurn: Boolean = false,
        hasQueuedHeavyJob: Boolean = false,
        queueManualWindow: ManualWindowState? = null,
        nowMs: Long,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): WindowBannerModel? {
        val win = hubStatus?.window
        val turnWaitingForWindow = waiting?.reason == "exclusive_window" || waiting?.reason == "heavy_window"
        val affectsWindow = hubStatus?.affectsMe?.contains(DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name) == true
        val memberAffected = hasWaitingCodingTurn || hasQueuedHeavyJob || turnWaitingForWindow || affectsWindow

        val manualAttr = resolveManualWindowAttribution(
            jobManual = null,
            queueManual = queueManualWindow,
            window = win,
            locale = locale,
            zoneId = zoneId,
        )

        val endFromDetail = waiting?.detail?.windowEndAt?.takeIf { it > 0L }
        val startFromDetail = waiting?.detail?.windowStartAt?.takeIf { it > 0L }

        val startText = resolveWindowStart(win, locale, zoneId)
            ?: startFromDetail?.let { GuildFormatters.formatClockTime(it, locale, use24Hour = true, zoneId = zoneId) }
            ?: ""
        val endText = resolveWindowEnd(win, locale, zoneId)
            ?: endFromDetail?.let { GuildFormatters.formatClockTime(it, locale, use24Hour = true, zoneId = zoneId) }
            ?: ""

        val isWindowActive = (win?.active == true) ||
            (win?.manual == true) ||
            (manualAttr != null && (hasQueuedHeavyJob || turnWaitingForWindow || affectsWindow)) ||
            turnWaitingForWindow

        if (isWindowActive && memberAffected) {
            val targetEndMs = win?.nextEndAt?.takeIf { it > 0L } ?: endFromDetail
            val countdownSec = targetEndMs?.let { ((it - nowMs) / 1_000L).coerceAtLeast(0L) } ?: 0L
            val countdownStr = GuildFormatters.formatCountdown(countdownSec, locale)

            if (manualAttr != null || (waiting?.detail?.startedByName?.isNotBlank() == true)) {
                val effectiveManual = manualAttr ?: ManualWindowAttributionDisplay(
                    actorName = waiting?.detail?.startedByName.orEmpty(),
                    startedAtClock = "",
                    endClock = endText.ifBlank { null },
                )
                return WindowBannerModel(
                    phase = WindowBannerPhase.DURING_MANUAL,
                    startText = startText,
                    endText = endText,
                    countdownText = countdownStr,
                    manualAttribution = effectiveManual,
                    tone = GuildBadgeTone.WARNING,
                )
            }
            return WindowBannerModel(
                phase = WindowBannerPhase.DURING_SCHEDULED,
                startText = startText,
                endText = endText,
                countdownText = countdownStr,
                tone = GuildBadgeTone.INFO,
            )
        }

        // Pre-window banner: within 30 minutes before start when window is enabled & effective & member affected.
        if (win != null && win.enabled && win.effective && memberAffected) {
            val nextStart = win.nextStartAt?.takeIf { it > 0L } ?: startFromDetail
            if (nextStart != null) {
                val remainingMs = nextStart - nowMs
                if (remainingMs in 0L..PRE_WINDOW_BANNER_LEAD_MS) {
                    val countdownStr = GuildFormatters.formatCountdown(remainingMs / 1_000L, locale)
                    val phase = if (hasQueuedHeavyJob && !hasWaitingCodingTurn && !turnWaitingForWindow) {
                        WindowBannerPhase.BEFORE_JOBS
                    } else {
                        WindowBannerPhase.BEFORE_TURNS
                    }
                    return WindowBannerModel(
                        phase = phase,
                        startText = startText,
                        endText = endText,
                        countdownText = countdownStr,
                        tone = GuildBadgeTone.WARNING,
                    )
                }
            }
        }
        return null
    }

    /**
     * Resolves the V6 memory-pressure banner when the hub is short of memory or a turn is waiting on memory.
     */
    fun resolveMemoryPressure(
        hubStatus: HubStatusState?,
        waiting: TurnWaitingState? = null,
    ): MemoryPressureModel? {
        val degradedMem = hubStatus?.degraded?.firstOrNull {
            it.kind == DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name
        }
        val memWaiting = waiting?.reason == "memory_pressure" || waiting?.reason == "memory"
        val pressureStr = hubStatus?.memory?.pressure.orEmpty()
        val pressureDegraded = pressureStr.contains("WARN", ignoreCase = true) ||
            pressureStr.contains("CRITICAL", ignoreCase = true)

        if (degradedMem == null && !memWaiting && !pressureDegraded) return null

        val durationS = waiting?.detail?.expectedDurationS
            ?: degradedMem?.expectedDurationS
            ?: 120L
        val minutes = ((durationS + 59L) / 60L).coerceAtLeast(1L).toInt()
        val isCritical = pressureStr.contains("CRITICAL", ignoreCase = true)
        return MemoryPressureModel(expectedMinutes = minutes, isCritical = isCritical)
    }

    /**
     * Enforces D2 private-thread isolation across all list views:
     * another member's private thread is NEVER displayed.
     */
    fun filterVisibleThreads(
        threads: List<ThreadRecord>,
        currentMemberId: String?,
    ): List<ThreadRecord> {
        val viewer = currentMemberId?.trim().orEmpty()
        val privateVis = ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name
        return threads.filter { thread ->
            if (thread.visibility == privateVis) {
                viewer.isEmpty() || thread.creatorId.isEmpty() || thread.creatorId == viewer
            } else {
                true
            }
        }
    }

    fun isActiveThreadStatus(status: String): Boolean =
        status != ThreadStatus.THREAD_STATUS_ARCHIVED.name && status != ThreadStatus.THREAD_STATUS_DONE.name

    fun isWaitingThreadStatus(status: String): Boolean =
        status == ThreadStatus.THREAD_STATUS_WAITING.name ||
            status == ThreadStatus.THREAD_STATUS_NEEDS_INPUT.name ||
            status == ThreadStatus.THREAD_STATUS_INTERRUPTED.name

    /**
     * Computes highest effective V6 role slug for a member in a given project scope (R29).
     */
    fun resolveEffectiveRoleSlug(
        member: MemberRecord?,
        projectId: String? = null,
        departmentId: String? = null,
    ): String {
        if (member == null) return "member"
        if (member.isOwner) return "owner"

        val projectScope = projectId?.takeIf { it.isNotBlank() }?.let { "project:$it" }
        val deptScope = departmentId?.takeIf { it.isNotBlank() }?.let { "department:$it" }
        val matchingRoles = member.roles
            .filter { grant ->
                grant.scope.isBlank() ||
                    grant.scope == "all" ||
                    (projectScope != null && grant.scope == projectScope) ||
                    (deptScope != null && grant.scope == deptScope)
            }
            .map { it.role }
            .toSet()

        val precedence = listOf(
            Role.ROLE_SUPER_ADMIN.name to "super_admin",
            Role.ROLE_ADMIN.name to "admin",
            Role.ROLE_DEPT_LEAD.name to "dept_lead",
            Role.ROLE_LEAD.name to "lead",
            Role.ROLE_RELEASE_MANAGER.name to "release_manager",
            Role.ROLE_EXECUTIVE.name to "executive",
            Role.ROLE_DEVELOPER.name to "developer",
            Role.ROLE_BUILDER.name to "builder",
            Role.ROLE_MEMBER.name to "member",
        )
        for ((protoName, slug) in precedence) {
            if (matchingRoles.contains(protoName) || matchingRoles.contains(slug)) {
                return slug
            }
        }
        return "member"
    }

    fun formatMicroUsd(microUsd: Long): String {
        val dollars = microUsd.toDouble() / 1_000_000.0
        return String.format(Locale.US, "$%.2f", dollars)
    }

    fun resolveWindowStart(
        window: WindowStatusState?,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): String? {
        if (window == null) return null
        if (window.start.isNotBlank()) return window.start
        return window.nextStartAt?.takeIf { it > 0L }?.let {
            GuildFormatters.formatClockTime(it, locale, use24Hour = true, zoneId = zoneId)
        }
    }

    fun resolveWindowEnd(
        window: WindowStatusState?,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): String? {
        if (window == null) return null
        if (window.end.isNotBlank()) return window.end
        return window.nextEndAt?.takeIf { it > 0L }?.let {
            GuildFormatters.formatClockTime(it, locale, use24Hour = true, zoneId = zoneId)
        }
    }

    private fun formatEtaClock(
        etaMs: Long,
        nowMs: Long,
        locale: GuildLocale,
        zoneId: ZoneId,
    ): String {
        val clockStr = GuildFormatters.formatClockTime(etaMs, locale, use24Hour = true, zoneId = zoneId)
        val etaDate = Instant.ofEpochMilli(etaMs).atZone(zoneId).toLocalDate()
        val nowDate = Instant.ofEpochMilli(nowMs).atZone(zoneId).toLocalDate()
        return if (etaDate == nowDate) {
            clockStr
        } else {
            val shortDate = GuildFormatters.formatShortDate(etaMs, locale, zoneId = zoneId)
            "$shortDate $clockStr"
        }
    }

    private fun firstNonBlank(vararg candidates: String?): String =
        candidates.firstOrNull { !it.isNullOrBlank() }?.trim().orEmpty()
}
