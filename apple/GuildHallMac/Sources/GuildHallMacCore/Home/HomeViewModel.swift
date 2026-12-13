// GuildHallMacCore — P02 Home ViewModel and shared V6 Build Queue / Exclusive-Window presentation logic.
// Spec: Dev Plan §4.7, §7.4, §7.13, §14.1, §19.19, §22 WP-141; Master Plan 19.3, R13, R14, R42, R48, R50, R56.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

/// Filter tabs for the P02 Home active threads card.
public enum HomeThreadFilter: String, CaseIterable, Sendable, Identifiable {
    case all
    case shared
    case myPrivate

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.home.threads.all"
        case .shared: return "mac.home.threads.shared"
        case .myPrivate: return "mac.home.threads.private"
        }
    }
}

/// Resolved display model for a single build job row in P02 Home "My jobs" strip and P04 Project overview.
public struct HomeJobRowModel: Identifiable, Sendable, Equatable {
    public let id: String
    public let job: BuildJobRecord
    public let title: String
    public let projectName: String
    public let kindLabel: String
    public let stateLabel: String
    public let stateTone: GuildBadgeTone
    public let stateIcon: GuildIcon
    public let position: Int32?
    public let positionBadge: String?
    public let routeLabel: String
    public let routeIcon: GuildIcon
    public let routeTone: GuildBadgeTone
    public let etaText: String?
    public let windowWaitText: String?
    public let manualWindowAttribution: String?
    public let isActive: Bool
}

/// Resolved V6 dynamic exclusive-window banner model for P02 Home (R13, R14, R37, R48).
/// Always rendered from `{start}`, `{end}`, and `{countdown}` — never hardcoded clock literals.
public struct HomeWindowBannerModel: Sendable, Equatable {
    public let isActive: Bool
    public let isManual: Bool
    public let startTime: String
    public let endTime: String
    public let countdownText: String
    public let headlineText: String
    public let scheduleRangeText: String?
    public let countdownBadgeText: String?
    public let startedByAttribution: String?
    public let tone: GuildBadgeTone
}

/// Shared pure presentation engine for build jobs, queue ETA (R48), routes (`hub`/`node:`/`cloud:`/window),
/// and dynamic exclusive-window banners (R13, R37, R48).
public enum BuildJobPresentation {
    public static func isActiveState(_ state: String) -> Bool {
        switch state {
        case Guildhall_V1_JobState.queued.protoEnumName,
             Guildhall_V1_JobState.held.protoEnumName,
             Guildhall_V1_JobState.preparing.protoEnumName,
             Guildhall_V1_JobState.running.protoEnumName:
            return true
        default:
            return false
        }
    }

    public static func isQueuedOrHeldState(_ state: String) -> Bool {
        switch state {
        case Guildhall_V1_JobState.queued.protoEnumName,
             Guildhall_V1_JobState.held.protoEnumName,
             Guildhall_V1_JobState.preparing.protoEnumName:
            return true
        default:
            return false
        }
    }

    public static func isWindowWaiting(_ job: BuildJobRecord) -> Bool {
        if job.route?.kind == Guildhall_V1_RouteKind.window.protoEnumName {
            return true
        }
        return job.waitingReason == "heavy_window"
    }

    public static func isHeavyJob(_ job: BuildJobRecord) -> Bool {
        job.resourceClass == Guildhall_V1_ResourceClass.heavy.protoEnumName || isWindowWaiting(job)
    }

    public static func stateMetadata(for state: String, locale: GuildLocale) -> (label: String, tone: GuildBadgeTone, icon: GuildIcon) {
        switch state {
        case Guildhall_V1_JobState.queued.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.queued", locale: locale), .info, .clockEta)
        case Guildhall_V1_JobState.held.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.held", locale: locale), .warning, .signing)
        case Guildhall_V1_JobState.preparing.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.preparing", locale: locale), .info, .buildQueue)
        case Guildhall_V1_JobState.running.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.running", locale: locale), .ai, .runs)
        case Guildhall_V1_JobState.succeeded.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.succeeded", locale: locale), .success, .checkCircle)
        case Guildhall_V1_JobState.failed.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.failed", locale: locale), .critical, .alertCritical)
        case Guildhall_V1_JobState.cancelled.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.cancelled", locale: locale), .neutral, .killSwitch)
        case Guildhall_V1_JobState.timedOut.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.timedOut", locale: locale), .critical, .clockEta)
        case Guildhall_V1_JobState.interrupted.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.interrupted", locale: locale), .warning, .alertWarning)
        case Guildhall_V1_JobState.replaced.protoEnumName:
            return (MacL10n.string("mac.home.myJobs.state.replaced", locale: locale), .neutral, .buildQueue)
        default:
            let fallback = state.replacingOccurrences(of: "JOB_STATE_", with: "").lowercased()
            return (fallback.isEmpty ? MacL10n.string("mac.home.myJobs.state.queued", locale: locale) : fallback, .neutral, .buildQueue)
        }
    }

    public static func kindLabel(for kind: String) -> String {
        let stripped = kind.replacingOccurrences(of: "JOB_KIND_", with: "").lowercased()
        guard !stripped.isEmpty, stripped != "unspecified" else { return "build" }
        return stripped.replacingOccurrences(of: "_", with: " ")
    }

    public static func routeMetadata(
        for job: BuildJobRecord,
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> (label: String, icon: GuildIcon, tone: GuildBadgeTone, windowWaitText: String?) {
        let kind = job.route?.kind ?? ""
        switch kind {
        case Guildhall_V1_RouteKind.node.protoEnumName:
            let nodeName = firstNonEmpty(job.route?.nodeName, job.nodeName, job.route?.nodeID, job.nodeID, "node")
            return (
                MacL10n.string("job.route.node", locale: locale, args: [nodeName]),
                .buildNode,
                .info,
                nil
            )

        case Guildhall_V1_RouteKind.cloud.protoEnumName:
            let runner = firstNonEmpty(job.route?.cloudRunnerName, job.route?.cloudRunnerID, "runner")
            return (
                MacL10n.string("job.route.cloud", locale: locale, args: [runner]),
                .cloudRunner,
                .ai,
                nil
            )

        case Guildhall_V1_RouteKind.window.protoEnumName:
            let waitText = heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
            return (
                MacL10n.string("job.route.window", locale: locale),
                .exclusiveWindow,
                .warning,
                waitText
            )

        case Guildhall_V1_RouteKind.hub.protoEnumName:
            let waitText = job.waitingReason == "heavy_window"
                ? heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
                : nil
            return (
                MacL10n.string("job.route.hub", locale: locale),
                .hubStatus,
                .neutral,
                waitText
            )

        default:
            if job.waitingReason == "heavy_window" {
                return (
                    MacL10n.string("job.route.window", locale: locale),
                    .exclusiveWindow,
                    .warning,
                    heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
                )
            }
            if let label = job.route?.label, !label.isEmpty {
                return (label, .hubStatus, .neutral, nil)
            }
            if !job.nodeName.isEmpty {
                return (
                    MacL10n.string("job.route.node", locale: locale, args: [job.nodeName]),
                    .buildNode,
                    .info,
                    nil
                )
            }
            return (MacL10n.string("job.route.hub", locale: locale), .hubStatus, .neutral, nil)
        }
    }

    public static func heavyWindowWaitText(
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String {
        if let start = resolvedWindowStart(window: window, locale: locale, timeZone: timeZone), !start.isEmpty {
            return MacL10n.string("job.wait.heavyWindow", locale: locale, args: [start])
        }
        return MacL10n.string("job.wait.heavyManual", locale: locale)
    }

    /// Formats V6 queue position + estimated start time (`eta_at`).
    /// When `eta_at` is nil or `<= 0` (< 3 samples), omits ETA cleanly and shows only position (R48, §19.19).
    public static func etaDisplayText(
        for job: BuildJobRecord,
        locale: GuildLocale,
        nowMs: Int64,
        timeZone: TimeZone = .current
    ) -> String? {
        guard isQueuedOrHeldState(job.state) else { return nil }
        let pos = job.position > 0 ? job.position : nil

        if let etaAt = job.etaAt, etaAt > 0 {
            let formattedTime = formatEtaClock(etaAt: etaAt, nowMs: nowMs, locale: locale, timeZone: timeZone)
            if let pos {
                return MacL10n.string("queue.eta.position", locale: locale, args: [String(pos), formattedTime])
            }
            return MacL10n.string("queue.eta", locale: locale, args: [formattedTime])
        }

        if let pos {
            return MacL10n.string("queue.eta.noEstimate", locale: locale, args: [String(pos)])
        }
        return nil
    }

    public static func manualWindowAttribution(
        jobManual: ManualWindowState?,
        queueManual: ManualWindowState?,
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String? {
        let end = resolvedWindowEnd(window: window, locale: locale, timeZone: timeZone) ?? ""
        if let m = jobManual ?? queueManual {
            let actor = firstNonEmpty(m.byName, m.by, MacL10n.string("role.admin", locale: locale))
            let timeStr = m.at > 0
                ? GuildL10n.formatClockTime(unixMs: m.at, locale: locale, use24Hour: true, timeZone: timeZone)
                : ""
            if !end.isEmpty, !timeStr.isEmpty {
                return MacL10n.string("window.manual.startedBy", locale: locale, args: [actor, timeStr, end])
            }
            if !timeStr.isEmpty {
                return MacL10n.string("hub.status.window.startedBy", locale: locale, args: [actor, timeStr])
            }
            return MacL10n.string("hub.status.window.startedBy", locale: locale, args: [actor, "—"])
        }
        if let window, window.manual, !window.manualBy.isEmpty {
            let timeStr: String
            if let at = window.manualAt, at > 0 {
                timeStr = GuildL10n.formatClockTime(unixMs: at, locale: locale, use24Hour: true, timeZone: timeZone)
            } else {
                timeStr = "—"
            }
            if !end.isEmpty {
                return MacL10n.string("window.manual.startedBy", locale: locale, args: [window.manualBy, timeStr, end])
            }
            return MacL10n.string("hub.status.window.startedBy", locale: locale, args: [window.manualBy, timeStr])
        }
        return nil
    }

    public static func makeRow(
        job: BuildJobRecord,
        projectName: String,
        window: WindowStatusState?,
        queueManualWindow: ManualWindowState?,
        locale: GuildLocale,
        nowMs: Int64,
        timeZone: TimeZone = .current
    ) -> HomeJobRowModel {
        let st = stateMetadata(for: job.state, locale: locale)
        let rt = routeMetadata(for: job, window: window, locale: locale, timeZone: timeZone)
        let isQueuedOrHeld = isQueuedOrHeldState(job.state)
        let pos: Int32? = (isQueuedOrHeld && job.position > 0) ? job.position : nil
        let posBadge: String? = pos.map { MacL10n.string("mac.home.myJobs.positionBadge", locale: locale, args: [String($0)]) }
        let kind = kindLabel(for: job.kind)
        let displayTitle = !job.title.isEmpty ? job.title : "\(kind.capitalized) · \(projectName)"
        let eta = etaDisplayText(for: job, locale: locale, nowMs: nowMs, timeZone: timeZone)
        let manualAttr: String? = (isHeavyJob(job) || job.manualWindow != nil || (window?.manual ?? false))
            ? manualWindowAttribution(
                jobManual: job.manualWindow,
                queueManual: queueManualWindow,
                window: window,
                locale: locale,
                timeZone: timeZone
            )
            : nil

        return HomeJobRowModel(
            id: job.id,
            job: job,
            title: displayTitle,
            projectName: projectName,
            kindLabel: kind,
            stateLabel: st.label,
            stateTone: st.tone,
            stateIcon: st.icon,
            position: pos,
            positionBadge: posBadge,
            routeLabel: rt.label,
            routeIcon: rt.icon,
            routeTone: rt.tone,
            etaText: eta,
            windowWaitText: rt.windowWaitText,
            manualWindowAttribution: manualAttr,
            isActive: isActiveState(job.state)
        )
    }

    public static func resolvedWindowStart(
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String? {
        guard let window else { return nil }
        if !window.start.isEmpty { return window.start }
        if let nextStart = window.nextStartAt, nextStart > 0 {
            return GuildL10n.formatClockTime(unixMs: nextStart, locale: locale, use24Hour: true, timeZone: timeZone)
        }
        return nil
    }

    public static func resolvedWindowEnd(
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String? {
        guard let window else { return nil }
        if !window.end.isEmpty { return window.end }
        if let nextEnd = window.nextEndAt, nextEnd > 0 {
            return GuildL10n.formatClockTime(unixMs: nextEnd, locale: locale, use24Hour: true, timeZone: timeZone)
        }
        return nil
    }

    private static func formatEtaClock(
        etaAt: Int64,
        nowMs: Int64,
        locale: GuildLocale,
        timeZone: TimeZone
    ) -> String {
        let clockStr = GuildL10n.formatClockTime(unixMs: etaAt, locale: locale, use24Hour: true, timeZone: timeZone)
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        let etaDate = Date(timeIntervalSince1970: Double(etaAt) / 1000.0)
        let nowDate = Date(timeIntervalSince1970: Double(nowMs) / 1000.0)
        if calendar.isDate(etaDate, inSameDayAs: nowDate) {
            return clockStr
        }
        let shortDate = GuildL10n.formatShortDate(unixMs: etaAt, locale: locale, timeZone: timeZone)
        return "\(shortDate) \(clockStr)"
    }

    private static func firstNonEmpty(_ values: String?...) -> String {
        for v in values {
            if let v, !v.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                return v
            }
        }
        return ""
    }
}

/// Main-actor observable ViewModel for P02 Home.
/// Directly reads `AppStore`'s `@Observable` stores (`buildQueueStore`, `inboxStore`, `hubStatusStore`,
/// `projectStore`) so any `buildq` / `me` / `hub` stream event updates the UI instantaneously (< 50 ms).
@Observable
@MainActor
public final class HomeViewModel {
    public let appStore: AppStore
    public let timeZone: TimeZone
    public var threadFilter: HomeThreadFilter = .all
    public var isRefreshing: Bool = false
    public var lastError: String?

    public init(appStore: AppStore, timeZone: TimeZone = .current) {
        self.appStore = appStore
        self.timeZone = timeZone
    }

    /// Role capability set for the signed-in member.
    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public func greeting(locale: GuildLocale) -> String {
        let name = appStore.currentMember?.name
        let displayName = (name?.isEmpty == false) ? name! : MacL10n.string("role.member", locale: locale)
        return MacL10n.string("home.greeting", locale: locale, args: [displayName])
    }

    /// Shows the P28 setup prompt card to admins only while core setup steps (1–5) are incomplete.
    public func shouldShowSetupPrompt(setupController: SetupWizardController?) -> Bool {
        guard roleSet.canViewSetupWizard else { return false }
        if let setupController {
            return !setupController.allCoreStepsComplete
        }
        return true
    }

    // MARK: - Active Threads (shared + caller's own private threads)

    /// All visible active threads across loaded projects and `me.myThreads`, deduplicated and sorted by recency.
    public var allVisibleThreads: [ThreadRecord] {
        let memberID = appStore.currentMember?.id ?? ""
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        var byID: [String: ThreadRecord] = [:]

        for thread in appStore.inboxStore.state.myThreads {
            byID[thread.id] = thread
        }
        for (_, list) in appStore.projectStore.threadsByProject {
            for thread in list {
                byID[thread.id] = thread
            }
        }
        for (_, pState) in appStore.projectStore.projectStates where pState.base.hasSnapshot {
            for thread in pState.threads {
                byID[thread.id] = thread
            }
        }

        // Strict privacy guard (D2): never display another member's private thread.
        let visible = byID.values.filter { thread in
            if thread.visibility == privateVis {
                return memberID.isEmpty || thread.creatorID.isEmpty || thread.creatorID == memberID
            }
            return true
        }

        return visible.sorted { lhs, rhs in
            if lhs.updatedAt != rhs.updatedAt {
                return lhs.updatedAt > rhs.updatedAt
            }
            return lhs.id < rhs.id
        }
    }

    /// Active (non-archived, non-done) threads filtered by `threadFilter`.
    public var filteredActiveThreads: [ThreadRecord] {
        let archived = Guildhall_V1_ThreadStatus.archived.protoEnumName
        let done = Guildhall_V1_ThreadStatus.done.protoEnumName
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        let sharedVis = Guildhall_V1_ThreadVisibility.shared.protoEnumName

        return allVisibleThreads.filter { thread in
            guard thread.status != archived && thread.status != done else { return false }
            switch threadFilter {
            case .all:
                return true
            case .shared:
                return thread.visibility == sharedVis || thread.visibility.isEmpty
            case .myPrivate:
                return thread.visibility == privateVis
            }
        }
    }

    public func projectName(for projectID: String) -> String {
        guard !projectID.isEmpty else { return "" }
        return appStore.projectStore.projects.first(where: { $0.id == projectID })?.name ?? projectID
    }

    // MARK: - "My jobs" Live Strip (subscribes reactively to `buildq` + `me` + `hub`)

    /// Member's live jobs merged from `buildQueueStore` and `inboxStore.myJobs` (fresher `buildq` data wins).
    public var myRawJobs: [BuildJobRecord] {
        let memberID = appStore.currentMember?.id ?? ""
        var byID: [String: BuildJobRecord] = [:]

        for job in appStore.inboxStore.state.myJobs {
            byID[job.id] = job
        }
        for job in appStore.buildQueueStore.state.jobs {
            if memberID.isEmpty || job.initiatorID.isEmpty || job.initiatorID == memberID || byID[job.id] != nil {
                byID[job.id] = job
            }
        }

        return byID.values.sorted { lhs, rhs in
            let lRank = sortRank(for: lhs.state)
            let rRank = sortRank(for: rhs.state)
            if lRank != rRank { return lRank < rRank }
            if BuildJobPresentation.isQueuedOrHeldState(lhs.state), lhs.position != rhs.position {
                if lhs.position == 0 { return false }
                if rhs.position == 0 { return true }
                return lhs.position < rhs.position
            }
            let lTime = lhs.endedAt ?? lhs.startedAt ?? lhs.enqueuedAt
            let rTime = rhs.endedAt ?? rhs.startedAt ?? rhs.enqueuedAt
            if lTime != rTime { return lTime > rTime }
            return lhs.id < rhs.id
        }
    }

    public var runningJobCount: Int {
        let running = Guildhall_V1_JobState.running.protoEnumName
        let preparing = Guildhall_V1_JobState.preparing.protoEnumName
        return myRawJobs.filter { $0.state == running || $0.state == preparing }.count
    }

    public var queuedJobCount: Int {
        let queued = Guildhall_V1_JobState.queued.protoEnumName
        let held = Guildhall_V1_JobState.held.protoEnumName
        return myRawJobs.filter { $0.state == queued || $0.state == held }.count
    }

    public func myJobRows(locale: GuildLocale, nowMs: Int64? = nil) -> [HomeJobRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        let queueManual = appStore.buildQueueStore.state.status?.manualWindow
        return myRawJobs.map { job in
            BuildJobPresentation.makeRow(
                job: job,
                projectName: projectName(for: job.projectID),
                window: window,
                queueManualWindow: queueManual,
                locale: locale,
                nowMs: now,
                timeZone: timeZone
            )
        }
    }

    /// Computes the V6 dynamic exclusive-window banner for P02 Home (R13, R14, R37, R48).
    /// Returns `nil` when no window affects this member and no manual window is active.
    public func windowBanner(locale: GuildLocale, nowMs: Int64? = nil) -> HomeWindowBannerModel? {
        let status = appStore.hubStatusStore.hubState.status
        let window = status?.window
        let queueManual = appStore.buildQueueStore.state.status?.manualWindow
        let jobManual = myRawJobs.compactMap(\.manualWindow).first
        let now = nowMs ?? appStore.clock.nowMs()

        let isManualActive = (window?.manual ?? false) || queueManual != nil || jobManual != nil
        let windowStateOpen = window?.state == Guildhall_V1_WindowState.active.protoEnumName
            || window?.state == Guildhall_V1_WindowState.draining.protoEnumName
        let isWindowActive = (window?.active ?? false) || windowStateOpen || isManualActive

        let windowKind = Guildhall_V1_DegradedKind.windowActive.protoEnumName
        let affectsViaHub = status?.affectsMe.contains(windowKind) ?? false
        let hasWindowWaitingJob = myRawJobs.contains { BuildJobPresentation.isActiveState($0.state) && BuildJobPresentation.isWindowWaiting($0) }
        let hasHeavyQueuedJob = myRawJobs.contains { BuildJobPresentation.isQueuedOrHeldState($0.state) && BuildJobPresentation.isHeavyJob($0) }
        let hasWaitingTurn = allVisibleThreads.contains { $0.waitingReason == "exclusive_window" }
        let hasAnyActiveWork = !myRawJobs.filter({ BuildJobPresentation.isActiveState($0.state) }).isEmpty || !filteredActiveThreads.isEmpty

        let shouldDisplay: Bool
        if isManualActive {
            shouldDisplay = true
        } else if isWindowActive {
            shouldDisplay = affectsViaHub || hasWindowWaitingJob || hasHeavyQueuedJob || hasWaitingTurn || hasAnyActiveWork
        } else if let window, window.enabled && window.effective {
            if hasWindowWaitingJob {
                shouldDisplay = true
            } else if affectsViaHub || hasHeavyQueuedJob || hasWaitingTurn {
                if let nextStart = window.nextStartAt {
                    let remaining = nextStart - now
                    shouldDisplay = remaining >= 0 && remaining <= HubStatusStore.preWindowBannerLeadMs
                } else {
                    shouldDisplay = true
                }
            } else {
                shouldDisplay = false
            }
        } else {
            shouldDisplay = false
        }

        guard shouldDisplay else { return nil }

        let startStr = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone) ?? ""
        let endStr = BuildJobPresentation.resolvedWindowEnd(window: window, locale: locale, timeZone: timeZone) ?? ""

        let targetMs: Int64? = isWindowActive ? window?.nextEndAt : window?.nextStartAt
        let countdownStr: String
        if let targetMs {
            let remainingSec = max(0, (targetMs - now) / 1000)
            countdownStr = GuildL10n.formatCountdown(remainingSeconds: remainingSec, locale: locale)
        } else {
            countdownStr = ""
        }

        let startedByAttr = BuildJobPresentation.manualWindowAttribution(
            jobManual: jobManual,
            queueManual: queueManual,
            window: window,
            locale: locale,
            timeZone: timeZone
        )

        let headline: String
        if isManualActive, let manualSource = jobManual ?? queueManual {
            let actor = !manualSource.byName.isEmpty ? manualSource.byName : manualSource.by
            let startedAt = manualSource.at > 0
                ? GuildL10n.formatClockTime(unixMs: manualSource.at, locale: locale, use24Hour: true, timeZone: timeZone)
                : "—"
            if !endStr.isEmpty {
                headline = MacL10n.string("window.banner.manual", locale: locale, args: [actor, startedAt, endStr])
            } else {
                headline = MacL10n.string("heavyjobs.startedBy", locale: locale, args: [actor, startedAt])
            }
        } else if isManualActive, let window, !window.manualBy.isEmpty {
            let startedAt = (window.manualAt ?? 0) > 0
                ? GuildL10n.formatClockTime(unixMs: window.manualAt!, locale: locale, use24Hour: true, timeZone: timeZone)
                : "—"
            if !endStr.isEmpty {
                headline = MacL10n.string("window.banner.manual", locale: locale, args: [window.manualBy, startedAt, endStr])
            } else {
                headline = MacL10n.string("heavyjobs.startedBy", locale: locale, args: [window.manualBy, startedAt])
            }
        } else if isWindowActive {
            if !countdownStr.isEmpty && !endStr.isEmpty {
                headline = MacL10n.string("window.banner.active.turn", locale: locale, args: [endStr, countdownStr])
            } else if !endStr.isEmpty {
                headline = MacL10n.string("window.banner.during", locale: locale, args: [endStr])
            } else {
                headline = MacL10n.string("hub.status.window.title", locale: locale)
            }
        } else {
            if hasWindowWaitingJob || hasHeavyQueuedJob {
                if !countdownStr.isEmpty && !startStr.isEmpty {
                    headline = MacL10n.string("window.banner.before", locale: locale, args: [startStr, countdownStr])
                } else if !startStr.isEmpty {
                    headline = MacL10n.string("job.wait.heavyWindow", locale: locale, args: [startStr])
                } else {
                    headline = MacL10n.string("job.wait.heavyManual", locale: locale)
                }
            } else if !startStr.isEmpty && !endStr.isEmpty && !countdownStr.isEmpty {
                headline = MacL10n.string("window.banner.beforeTurns", locale: locale, args: [startStr, endStr, countdownStr])
            } else if !startStr.isEmpty && !countdownStr.isEmpty {
                headline = MacL10n.string("window.banner.before", locale: locale, args: [startStr, countdownStr])
            } else if !startStr.isEmpty {
                headline = MacL10n.string("job.wait.heavyWindow", locale: locale, args: [startStr])
            } else {
                headline = MacL10n.string("hub.status.window.title", locale: locale)
            }
        }

        let rangeText: String? = (!startStr.isEmpty && !endStr.isEmpty)
            ? MacL10n.string("mac.home.window.scheduleRange", locale: locale, args: [startStr, endStr])
            : nil
        let countdownBadge: String? = !countdownStr.isEmpty
            ? MacL10n.string("mac.home.window.countdownBadge", locale: locale, args: [countdownStr])
            : nil

        return HomeWindowBannerModel(
            isActive: isWindowActive,
            isManual: isManualActive,
            startTime: startStr,
            endTime: endStr,
            countdownText: countdownStr,
            headlineText: headline,
            scheduleRangeText: rangeText,
            countdownBadgeText: countdownBadge,
            startedByAttribution: startedByAttr,
            tone: isWindowActive ? .warning : .info
        )
    }

    // MARK: - Recent Activity / Unread Notifications & Pending Sign-offs

    public var unreadNotificationCount: Int32 {
        let stateUnread = appStore.inboxStore.state.unread
        if stateUnread > 0 { return stateUnread }
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        return Int32(appStore.inboxStore.state.notifications.filter { $0.state == unreadEnum }.count)
    }

    public var recentNotifications: [NotificationRecord] {
        Array(
            appStore.inboxStore.state.notifications
                .sorted { $0.at > $1.at }
                .prefix(6)
        )
    }

    public var pendingSignoffs: [SignOffRequestRecord] {
        let held = Guildhall_V1_SignOffState.pending.protoEnumName
        return appStore.inboxStore.state.signoffCards.filter {
            $0.state.isEmpty || $0.state == held
        }
    }

    // MARK: - Refresh from Hub

    public func refresh() async {
        guard let rpc = appStore.rpcClient else { return }
        isRefreshing = true
        lastError = nil
        defer { isRefreshing = false }

        await appStore.projectStore.loadProjects(rpc: rpc)
        for project in appStore.projectStore.projects {
            await appStore.projectStore.loadThreads(projectID: project.id, rpc: rpc)
        }
        do {
            let queueResp = try await rpc.listQueue(includeRecent: true, mineOnly: false)
            var nextBuildq = appStore.buildQueueStore.state
            nextBuildq.jobs = queueResp.jobs.map(BuildJobRecord.from)
            if queueResp.hasStatus {
                nextBuildq.status = .from(queueResp.status)
            }
            appStore.buildQueueStore.apply(nextBuildq)
        } catch {
            lastError = error.localizedDescription
        }
    }

    private func sortRank(for state: String) -> Int {
        switch state {
        case Guildhall_V1_JobState.running.protoEnumName: return 0
        case Guildhall_V1_JobState.preparing.protoEnumName: return 1
        case Guildhall_V1_JobState.queued.protoEnumName: return 2
        case Guildhall_V1_JobState.held.protoEnumName: return 3
        case Guildhall_V1_JobState.interrupted.protoEnumName: return 4
        case Guildhall_V1_JobState.failed.protoEnumName: return 5
        default: return 6
        }
    }
}
