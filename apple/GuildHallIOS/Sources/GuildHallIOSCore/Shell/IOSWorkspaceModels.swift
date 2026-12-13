// GuildHallIOSCore — Typed domain models, queue ETA formatter, Windows signing labels,
// cloud-runner route labels, and optimistic board conflict models across all 28 iOS pages.
// Spec: Dev Plan §4.7, §9.1–§9.14, §14.1, WP-203..WP-206, WP-307; Master Plan R6, R13, R36–R50.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState

// MARK: - Build Queue ETA & Signing Presentation (WP-204, WP-205, WP-191, WP-193, WP-196)

/// Windows signing badge projection (R45, WP-193, WP-205).
public struct IOSWindowsSigningBadge: Sendable, Equatable {
    public let label: String
    public let tone: GuildBadgeTone
    public let smartScreenNote: String

    public init(label: String, tone: GuildBadgeTone, smartScreenNote: String) {
        self.label = label
        self.tone = tone
        self.smartScreenNote = smartScreenNote
    }
}

/// Pure formatting helpers for queue ETA, route labels, window banners, and Windows signing badges.
public enum IOSBuildPresentation {
    public static let minimumETASamples = 3

    /// Computes ETA line per WP-196 / WP-204:
    /// - When `sampleCount >= 3` and `etaAtMs != nil`: `"Position {n} · starts about {time} (estimate)"`
    /// - When `sampleCount < 3` or `etaAtMs == nil`: `"Position {n}"` (position only).
    public static func queueETAText(
        position: Int32,
        etaAtMs: Int64?,
        sampleCount: Int,
        locale: GuildLocale,
        use24Hour: Bool = true,
        timeZone: TimeZone = .current
    ) -> String {
        guard sampleCount >= minimumETASamples, let etaAtMs, etaAtMs > 0 else {
            return IOSL10n.string("ios.home.queue.positionOnly", locale: locale, args: [String(position)])
        }
        let timeStr = GuildL10n.formatClockTime(
            unixMs: etaAtMs,
            locale: locale,
            use24Hour: use24Hour,
            timeZone: timeZone
        )
        return IOSL10n.string("ios.home.queue.etaPosition", locale: locale, args: [String(position), timeStr])
    }

    /// Formats route label including `cloud: <runner name>`, `node: <name>`, `hub`, or dynamic window wait.
    public static func routeLabel(
        routeKind: String,
        nodeName: String = "",
        cloudRunnerName: String = "",
        windowStart: String? = nil,
        locale: GuildLocale
    ) -> (label: String, icon: GuildIcon, tone: GuildBadgeTone) {
        switch routeKind.lowercased() {
        case "cloud", Guildhall_V1_RouteKind.cloud.protoEnumName.lowercased():
            let runner = cloudRunnerName.isEmpty ? "runner" : cloudRunnerName
            return ("cloud: \(runner)", .cloudRunner, .ai)
        case "node", Guildhall_V1_RouteKind.node.protoEnumName.lowercased():
            let node = nodeName.isEmpty ? "node" : nodeName
            return ("node: \(node)", .buildNode, .info)
        case "window", Guildhall_V1_RouteKind.window.protoEnumName.lowercased():
            if let start = windowStart, !start.isEmpty {
                let text = locale == .zhHans ? "等待重型任务窗口（\(start)）" : "waiting for heavy-job window (\(start))"
                return (text, .exclusiveWindow, .warning)
            }
            let text = locale == .zhHans ? "等待重型任务窗口" : "waiting for heavy-job window"
            return (text, .exclusiveWindow, .warning)
        default:
            return (IOSL10n.string("job.route.hub", locale: locale), .hubStatus, .neutral)
        }
    }

    /// Computes V6 Windows signing badge per R45 / WP-193 / WP-205:
    /// - `"none"` -> `"Unsigned"` / `"未签名"`
    /// - `"self_signed_test"` -> `"Test-signed, internal only"` / `"测试签名，仅限内部使用"`
    /// - `"local_pfx"` -> `nil` (production certificate, no warning badge).
    public static func windowsSigningBadge(
        provider: String,
        locale: GuildLocale
    ) -> IOSWindowsSigningBadge? {
        switch provider.lowercased() {
        case "none", "unsigned":
            return IOSWindowsSigningBadge(
                label: IOSL10n.string("ios.builds.windows.unsigned", locale: locale),
                tone: .warning,
                smartScreenNote: IOSL10n.string("ios.builds.windows.smartscreen", locale: locale)
            )
        case "self_signed_test", "test_signed":
            return IOSWindowsSigningBadge(
                label: IOSL10n.string("ios.builds.windows.testSigned", locale: locale),
                tone: .warning,
                smartScreenNote: IOSL10n.string("ios.builds.windows.smartscreen", locale: locale)
            )
        default:
            return nil
        }
    }

    /// Formats dynamic exclusive-window banner text using ONLY configured window `{start}`, `{end}`, `{countdown}`.
    public static func windowBannerText(
        window: WindowStatusState,
        isActive: Bool,
        remainingSeconds: Int64,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String {
        if window.manual, !window.manualBy.isEmpty {
            let atStr = window.manualAt.map { GuildL10n.formatClockTime(unixMs: $0, locale: locale, timeZone: timeZone) } ?? "—"
            return IOSL10n.string("ios.home.window.manualBy", locale: locale, args: [window.manualBy, atStr])
        }
        let countdown = GuildL10n.formatCountdown(remainingSeconds: remainingSeconds, locale: locale)
        if isActive {
            return IOSL10n.string("ios.home.window.bannerDuring", locale: locale, args: [window.end, countdown])
        }
        return IOSL10n.string("ios.home.window.bannerBefore", locale: locale, args: [window.start, countdown])
    }
}

// MARK: - Build Run / Job / Queue Models (P02, P07, P08, P12)

public struct IOSBuildJobItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let projectID: String
    public let threadID: String
    public let title: String
    public let kind: String
    public var state: String
    public let ownerMemberID: String
    public let ownerName: String
    public var position: Int32
    public var etaAtMs: Int64?
    public var etaSampleCount: Int
    public let routeKind: String
    public let nodeName: String
    public let cloudRunnerName: String
    public let windowsSigningProvider: String?
    public let signedWithSummary: String?
    public let artifactNames: [String]
    public let logText: String
    public let diffSummary: String
    public let changedFiles: [String]

    public init(
        id: String,
        projectID: String,
        threadID: String = "",
        title: String,
        kind: String = "compile",
        state: String = "queued",
        ownerMemberID: String,
        ownerName: String,
        position: Int32 = 1,
        etaAtMs: Int64? = nil,
        etaSampleCount: Int = 5,
        routeKind: String = "hub",
        nodeName: String = "",
        cloudRunnerName: String = "",
        windowsSigningProvider: String? = nil,
        signedWithSummary: String? = nil,
        artifactNames: [String] = [],
        logText: String = "",
        diffSummary: String = "",
        changedFiles: [String] = []
    ) {
        self.id = id
        self.projectID = projectID
        self.threadID = threadID
        self.title = title
        self.kind = kind
        self.state = state
        self.ownerMemberID = ownerMemberID
        self.ownerName = ownerName
        self.position = position
        self.etaAtMs = etaAtMs
        self.etaSampleCount = etaSampleCount
        self.routeKind = routeKind
        self.nodeName = nodeName
        self.cloudRunnerName = cloudRunnerName
        self.windowsSigningProvider = windowsSigningProvider
        self.signedWithSummary = signedWithSummary
        self.artifactNames = artifactNames
        self.logText = logText
        self.diffSummary = diffSummary
        self.changedFiles = changedFiles
    }
}

public struct IOSRunDetailItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let projectID: String
    public let threadID: String
    public let title: String
    public let kind: String
    public var state: String
    public let initiatorName: String
    public let backendModel: String
    public let durationSeconds: Int
    public let steps: [String]
    public let jobs: [IOSBuildJobItem]
    public let testsPassed: Int
    public let testsFailed: Int

    public init(
        id: String,
        projectID: String,
        threadID: String,
        title: String,
        kind: String = "turn",
        state: String = "succeeded",
        initiatorName: String,
        backendModel: String,
        durationSeconds: Int = 42,
        steps: [String] = [],
        jobs: [IOSBuildJobItem] = [],
        testsPassed: Int = 0,
        testsFailed: Int = 0
    ) {
        self.id = id
        self.projectID = projectID
        self.threadID = threadID
        self.title = title
        self.kind = kind
        self.state = state
        self.initiatorName = initiatorName
        self.backendModel = backendModel
        self.durationSeconds = durationSeconds
        self.steps = steps
        self.jobs = jobs
        self.testsPassed = testsPassed
        self.testsFailed = testsFailed
    }
}

// MARK: - Board & Backlog Models with Optimistic Concurrency (P22, P29)

public enum IOSBoardColumn: String, CaseIterable, Sendable, Equatable, Hashable, Codable, Identifiable {
    case backlog
    case todo
    case inProgress = "in_progress"
    case review
    case done

    public var id: String { rawValue }

    public func title(locale: GuildLocale) -> String {
        switch self {
        case .backlog: return locale == .zhHans ? "待整理" : "Backlog"
        case .todo: return locale == .zhHans ? "待办" : "To do"
        case .inProgress: return locale == .zhHans ? "进行中" : "In progress"
        case .review: return locale == .zhHans ? "评审中" : "Review"
        case .done: return locale == .zhHans ? "已完成" : "Done"
        }
    }
}

public struct IOSBacklogCard: Identifiable, Sendable, Equatable, Hashable, Codable {
    public let id: String
    public let projectID: String
    public var title: String
    public var notes: String
    public var column: IOSBoardColumn
    public var assigneeName: String
    public var priority: String
    public var version: Int64
    public var linkedThreadID: String?

    public init(
        id: String,
        projectID: String,
        title: String,
        notes: String = "",
        column: IOSBoardColumn,
        assigneeName: String = "",
        priority: String = "P1",
        version: Int64 = 1,
        linkedThreadID: String? = nil
    ) {
        self.id = id
        self.projectID = projectID
        self.title = title
        self.notes = notes
        self.column = column
        self.assigneeName = assigneeName
        self.priority = priority
        self.version = version
        self.linkedThreadID = linkedThreadID
    }
}

/// Optimistic concurrency conflict surfaced when moving/editing a P22 board card with stale `expectedVersion`.
public struct IOSBoardMoveConflict: Identifiable, Sendable, Equatable {
    public let id: String
    public let cardID: String
    public let attemptedColumn: IOSBoardColumn
    public let expectedVersion: Int64
    public let serverCard: IOSBacklogCard

    public init(
        cardID: String,
        attemptedColumn: IOSBoardColumn,
        expectedVersion: Int64,
        serverCard: IOSBacklogCard
    ) {
        self.id = "\(cardID)-\(serverCard.version)"
        self.cardID = cardID
        self.attemptedColumn = attemptedColumn
        self.expectedVersion = expectedVersion
        self.serverCard = serverCard
    }
}

// MARK: - Inbox, Notifications, Insights & Reports Models (P09, P14, P15, P23, P24, P25, P30)

public enum IOSInboxItemKind: String, Sendable, Equatable, Hashable {
    case question
    case releaseSignOff
    case interrupted
    case failedRun
    case ownershipTransfer
}

public struct IOSInboxItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let kind: IOSInboxItemKind
    public let title: String
    public let subtitle: String
    public let targetRoute: IOSRoute
    public var resolved: Bool

    public init(
        id: String,
        kind: IOSInboxItemKind,
        title: String,
        subtitle: String,
        targetRoute: IOSRoute,
        resolved: Bool = false
    ) {
        self.id = id
        self.kind = kind
        self.title = title
        self.subtitle = subtitle
        self.targetRoute = targetRoute
        self.resolved = resolved
    }
}

public struct IOSNotificationItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let category: String
    public let title: String
    public let body: String
    public var unread: Bool
    public let targetRoute: IOSRoute

    public init(
        id: String,
        category: String,
        title: String,
        body: String,
        unread: Bool = true,
        targetRoute: IOSRoute = .home
    ) {
        self.id = id
        self.category = category
        self.title = title
        self.body = body
        self.unread = unread
        self.targetRoute = targetRoute
    }
}

public struct IOSTeamTodaySummary: Sendable, Equatable {
    public let date: String
    public let activeMembers: Int
    public let sharedThreadsActive: Int
    public let buildsSucceededToday: Int
    public let openBlockers: [String]
    public let memberDrilldowns: [IOSTeamMemberDrilldown]

    public init(
        date: String,
        activeMembers: Int,
        sharedThreadsActive: Int,
        buildsSucceededToday: Int,
        openBlockers: [String],
        memberDrilldowns: [IOSTeamMemberDrilldown]
    ) {
        self.date = date
        self.activeMembers = activeMembers
        self.sharedThreadsActive = sharedThreadsActive
        self.buildsSucceededToday = buildsSucceededToday
        self.openBlockers = openBlockers
        self.memberDrilldowns = memberDrilldowns
    }
}

public struct IOSTeamMemberDrilldown: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let department: String
    public let sharedThreadsCount: Int
    public let completedRunsCount: Int
    public let activeMinutesToday: Int

    public init(
        id: String,
        name: String,
        department: String,
        sharedThreadsCount: Int,
        completedRunsCount: Int,
        activeMinutesToday: Int
    ) {
        self.id = id
        self.name = name
        self.department = department
        self.sharedThreadsCount = sharedThreadsCount
        self.completedRunsCount = completedRunsCount
        self.activeMinutesToday = activeMinutesToday
    }
}

public struct IOSMorningBrief: Sendable, Equatable {
    public let date: String
    public let highlights: [String]
    public let blockers: [String]
    public let buildSummary: String
    public let missedSchedule: Bool

    public init(
        date: String,
        highlights: [String],
        blockers: [String],
        buildSummary: String,
        missedSchedule: Bool = false
    ) {
        self.date = date
        self.highlights = highlights
        self.blockers = blockers
        self.buildSummary = buildSummary
        self.missedSchedule = missedSchedule
    }
}

/// P24 Usage & Activity Ledger summary. Every budget field is nullable (`nil` = Unlimited, R50).
public struct IOSLedgerSummary: Sendable, Equatable {
    public let activeMinutesMonth: Int
    public let tokensInMonth: Int64
    public let tokensOutMonth: Int64
    public let spendMicroMonth: Int64
    public let organizationBudgetCapMicro: Int64?
    public let projectBudgetCapMicro: Int64?
    public let memberBudgetCapMicro: Int64?

    public init(
        activeMinutesMonth: Int,
        tokensInMonth: Int64,
        tokensOutMonth: Int64,
        spendMicroMonth: Int64,
        organizationBudgetCapMicro: Int64? = nil,
        projectBudgetCapMicro: Int64? = nil,
        memberBudgetCapMicro: Int64? = nil
    ) {
        self.activeMinutesMonth = activeMinutesMonth
        self.tokensInMonth = tokensInMonth
        self.tokensOutMonth = tokensOutMonth
        self.spendMicroMonth = spendMicroMonth
        self.organizationBudgetCapMicro = organizationBudgetCapMicro
        self.projectBudgetCapMicro = projectBudgetCapMicro
        self.memberBudgetCapMicro = memberBudgetCapMicro
    }

    public var hasAnyBudgetCap: Bool {
        organizationBudgetCapMicro != nil || projectBudgetCapMicro != nil || memberBudgetCapMicro != nil
    }
}

public struct IOSDailyLogEntry: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let timeLabel: String
    public let summary: String
    public let projectName: String

    public init(id: String, timeLabel: String, summary: String, projectName: String) {
        self.id = id
        self.timeLabel = timeLabel
        self.summary = summary
        self.projectName = projectName
    }
}

// MARK: - Admin P18 / P19 / P20 & Phase 3 P10 / P11 / P13 / P26 Models

public struct IOSAdminAlertItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let kind: String
    public let severity: String
    public let title: String
    public let source: String
    public var state: String
    public var routedTo: String
    public var assignedTo: String
    public var ackedBy: String

    public init(
        id: String,
        kind: String,
        severity: String,
        title: String,
        source: String,
        state: String = "new",
        routedTo: String = "",
        assignedTo: String = "",
        ackedBy: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.severity = severity
        self.title = title
        self.source = source
        self.state = state
        self.routedTo = routedTo
        self.assignedTo = assignedTo
        self.ackedBy = ackedBy
    }
}

public struct IOSBuildNodeItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let platform: String
    public var state: String // online, busy, draining, offline
    public var enabled: Bool
    public let trustedSigning: Bool
    public let diskFreePercent: Int

    public init(
        id: String,
        name: String,
        platform: String,
        state: String = "online",
        enabled: Bool = true,
        trustedSigning: Bool = false,
        diskFreePercent: Int = 62
    ) {
        self.id = id
        self.name = name
        self.platform = platform
        self.state = state
        self.enabled = enabled
        self.trustedSigning = trustedSigning
        self.diskFreePercent = diskFreePercent
    }
}

public struct IOSCloudRunnerItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let provider: String
    public let repository: String
    public let enabled: Bool
    public let spendCapMicro: Int64? // nil = Unlimited
    public let spendMonthMicro: Int64

    public init(
        id: String,
        name: String,
        provider: String,
        repository: String,
        enabled: Bool,
        spendCapMicro: Int64? = nil,
        spendMonthMicro: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.provider = provider
        self.repository = repository
        self.enabled = enabled
        self.spendCapMicro = spendCapMicro
        self.spendMonthMicro = spendMonthMicro
    }
}

public struct IOSWallDeviceItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let mode: String // "full" default per R51
    public let scope: String
    public let appVersion: String

    public init(id: String, name: String, mode: String = "full", scope: String = "all_shared", appVersion: String = "1.0.0") {
        self.id = id
        self.name = name
        self.mode = mode
        self.scope = scope
        self.appVersion = appVersion
    }
}

public struct IOSAutomationItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let projectID: String
    public let autonomyLevel: String // L0, L1, L2, L3
    public let triggerSummary: String
    public var paused: Bool
    public let steps: [String]
    public let budgetCapMicro: Int64? // nil = Unlimited (R50)

    public init(
        id: String,
        name: String,
        projectID: String,
        autonomyLevel: String,
        triggerSummary: String,
        paused: Bool = false,
        steps: [String] = [],
        budgetCapMicro: Int64? = nil
    ) {
        self.id = id
        self.name = name
        self.projectID = projectID
        self.autonomyLevel = autonomyLevel
        self.triggerSummary = triggerSummary
        self.paused = paused
        self.steps = steps
        self.budgetCapMicro = budgetCapMicro
    }
}

public struct IOSLibraryItem: Identifiable, Sendable, Equatable, Hashable {
    public enum Kind: String, CaseIterable, Sendable, Equatable, Hashable {
        case agent
        case skill
        case prompt
    }

    public let id: String
    public let kind: Kind
    public let name: String
    public let summary: String
    public let usageCount: Int

    public init(id: String, kind: Kind, name: String, summary: String, usageCount: Int = 0) {
        self.id = id
        self.kind = kind
        self.name = name
        self.summary = summary
        self.usageCount = usageCount
    }
}

public struct IOSStageArchiveItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let projectID: String
    public let stageName: String
    public let closed: Bool
    public let documents: [(name: String, status: String)]
    public let snapshotID: String

    public init(
        id: String,
        projectID: String,
        stageName: String,
        closed: Bool,
        documents: [(name: String, status: String)],
        snapshotID: String
    ) {
        self.id = id
        self.projectID = projectID
        self.stageName = stageName
        self.closed = closed
        self.documents = documents
        self.snapshotID = snapshotID
    }

    public static func == (lhs: IOSStageArchiveItem, rhs: IOSStageArchiveItem) -> Bool {
        lhs.id == rhs.id && lhs.projectID == rhs.projectID && lhs.stageName == rhs.stageName
            && lhs.closed == rhs.closed && lhs.snapshotID == rhs.snapshotID
            && lhs.documents.count == rhs.documents.count
    }

    public func hash(into hasher: inout Hasher) {
        hasher.combine(id)
        hasher.combine(projectID)
        hasher.combine(stageName)
        hasher.combine(closed)
        hasher.combine(snapshotID)
    }
}

public struct IOSMemberDirectoryRow: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let feishuEmail: String
    public let department: String
    public let roles: [String]
    public let status: String // active, invited, deactivated
    public let isOwner: Bool

    public init(
        id: String,
        name: String,
        feishuEmail: String,
        department: String,
        roles: [String],
        status: String = "active",
        isOwner: Bool = false
    ) {
        self.id = id
        self.name = name
        self.feishuEmail = feishuEmail
        self.department = department
        self.roles = roles
        self.status = status
        self.isOwner = isOwner
    }
}

public struct IOSPermissionMatrixRow: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let area: String
    public let permission: String
    public let allowed: Bool
    public let grantSource: String

    public init(id: String, area: String, permission: String, allowed: Bool, grantSource: String) {
        self.id = id
        self.area = area
        self.permission = permission
        self.allowed = allowed
        self.grantSource = grantSource
    }
}

public struct IOSAuditLogRow: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let action: String
    public let actorName: String
    public let target: String
    public let client: String
    public let deviceID: String
    public let detail: String
    public let timestampMs: Int64

    public init(
        id: String,
        action: String,
        actorName: String,
        target: String,
        client: String,
        deviceID: String,
        detail: String,
        timestampMs: Int64
    ) {
        self.id = id
        self.action = action
        self.actorName = actorName
        self.target = target
        self.client = client
        self.deviceID = deviceID
        self.detail = detail
        self.timestampMs = timestampMs
    }
}

public struct IOSDeveloperAccountSummary: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let platform: String // Apple, Google Play, Windows
    public var status: IOSDeveloperAccountStatus
    public let accountLabel: String
    public let detail: String

    public init(
        id: String,
        platform: String,
        status: IOSDeveloperAccountStatus,
        accountLabel: String,
        detail: String
    ) {
        self.id = id
        self.platform = platform
        self.status = status
        self.accountLabel = accountLabel
        self.detail = detail
    }
}

public struct IOSAutomationPolicyRow: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let key: String
    public let titleEn: String
    public let titleZh: String
    public let valueSummary: String

    public init(id: String, key: String, titleEn: String, titleZh: String, valueSummary: String) {
        self.id = id
        self.key = key
        self.titleEn = titleEn
        self.titleZh = titleZh
        self.valueSummary = valueSummary
    }

    public func title(locale: GuildLocale) -> String {
        locale == .zhHans ? titleZh : titleEn
    }
}
